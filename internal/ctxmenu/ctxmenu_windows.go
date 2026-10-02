//go:build windows

package ctxmenu

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/HMuSeaB/wintuner/internal/winreg"
)

// location 是一个扫描位置。
type location struct {
	Where string
	Scope string
	Root  winreg.Root
	Key   string
}

// 要扫描的位置。Where 是给人看的说明，Key 是注册表路径。
var locations = []location{
	{"文件夹上", "当前用户", winreg.CURRENT_USER, `SOFTWARE\Classes\Directory\shell`},
	{"文件夹上", "所有用户", winreg.LOCAL_MACHINE, `SOFTWARE\Classes\Directory\shell`},
	{"空白处", "当前用户", winreg.CURRENT_USER, `SOFTWARE\Classes\Directory\Background\shell`},
	{"空白处", "所有用户", winreg.LOCAL_MACHINE, `SOFTWARE\Classes\Directory\Background\shell`},
}

// backupKey 存放被隐藏的项，用于还原。
//
// 只记"哪些被隐藏了"，不搬注册表内容——隐藏的做法是加一个
// LegacyDisable 值，原键原地不动。这样还原时只需删掉那个值，
// 比搬来搬去安全得多（搬的过程中丢数据就麻烦了）。
const backupKey = `SOFTWARE\WinTuner\HiddenContextMenu`

// List 列出所有静态右键菜单项。
func List() ([]Item, error) {
	hidden := loadHidden()
	var out []Item
	seen := map[string]bool{}

	for _, loc := range locations {
		k, err := winreg.Open(loc.Root, loc.Key)
		if err != nil {
			continue // 这个位置不存在，跳过
		}
		names, err := k.SubKeyNames()
		k.Close()
		if err != nil {
			continue
		}

		for _, n := range names {
			// 同名项在"文件夹"和"空白处"都会出现，但用途可能不同，
			// 所以用位置+名字作为唯一标识。
			id := loc.Where + "|" + loc.Scope + "|" + n
			if seen[id] {
				continue
			}
			seen[id] = true

			sub := loc.Key + `\` + n
			label := n
			if v, err := readDefault(loc.Root, sub); err == nil && v != "" {
				label = resolveLabel(v)
			}
			// 隐藏的做法是设 MUIVerb 之外的 LegacyDisable 值。
			_, hiddenNow := hidden[id]

			out = append(out, Item{
				ID:      id,
				Label:   label,
				Where:   loc.Where,
				Scope:   loc.Scope,
				Vendor:  vendorOf(n, label),
				System:  isSystem(n),
				Enabled: !hiddenNow,
				Command: readCommand(loc.Root, sub),
			})
		}
	}

	// 系统自带的排后面：用户要清理的是第三方那些。
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].System != out[j].System {
			return !out[i].System
		}
		if out[i].Enabled != out[j].Enabled {
			return out[i].Enabled
		}
		return out[i].Label < out[j].Label
	})
	return out, nil
}

// Hide 隐藏一条菜单项。
//
// 用 LegacyDisable 而不是删键：原注册表项原地不动，
// 想还原只需把那个值删掉。删键虽然也能靠备份重建，
// 但万一备份不全就得重装软件了。
func Hide(id string) error {
	loc, name, err := parseID(id)
	if err != nil {
		return err
	}
	if isSystem(name) {
		return fmt.Errorf("%s 是系统自带项，不允许隐藏", name)
	}

	sub := loc.Key + `\` + name
	k, err := winreg.OpenWrite(loc.Root, sub)
	if err != nil {
		return fmt.Errorf("打不开 %s（可能需要管理员权限）: %w", name, err)
	}
	defer k.Close()

	// 值名就叫 LegacyDisable，内容是空字符串——这是 shell 认的写法。
	if err := k.SetString("LegacyDisable", ""); err != nil {
		return fmt.Errorf("写入 LegacyDisable 失败: %w", err)
	}

	mark := loadHidden()
	mark[id] = true
	return saveHidden(mark)
}

// Show 还原一条被隐藏的菜单项。
func Show(id string) error {
	loc, name, err := parseID(id)
	if err != nil {
		return err
	}
	sub := loc.Key + `\` + name
	k, err := winreg.OpenWrite(loc.Root, sub)
	if err != nil {
		// 键不存在也算还原成功——本来就没被隐藏，没什么可做的。
		return nil
	}
	defer k.Close()

	if err := k.DeleteValue("LegacyDisable"); err != nil {
		// 删除一个不存在的值本来就会报错，这不是失败。
		return nil
	}

	mark := loadHidden()
	delete(mark, id)
	return saveHidden(mark)
}

// parseID 把 "位置|范围|名字" 拆回注册表路径。
func parseID(id string) (location, string, error) {
	parts := strings.SplitN(id, "|", 3)
	if len(parts) != 3 {
		return location{}, "", fmt.Errorf("标识格式不对: %q", id)
	}
	for _, loc := range locations {
		if loc.Where == parts[0] && loc.Scope == parts[1] {
			return loc, parts[2], nil
		}
	}
	return location{}, "", fmt.Errorf("未知位置: %q", id)
}

// ---------- 辅助 ----------

func readDefault(root winreg.Root, sub string) (string, error) {
	k, err := winreg.Open(root, sub)
	if err != nil {
		return "", err
	}
	defer k.Close()
	return k.GetString("")
}

func readCommand(root winreg.Root, sub string) string {
	// 菜单项的命令写在子键 command 的默认值里。
	k, err := winreg.Open(root, sub+`\command`)
	if err != nil {
		return ""
	}
	defer k.Close()
	v, err := k.GetString("")
	if err != nil {
		return ""
	}
	return v
}

// resolveLabel 处理 @dll,-1234 这种间接引用。
//
// 直接显示原始串对用户毫无意义（谁看得懂 @shell32.dll,-8506），
// 但也别去解析资源——那是另一个工程量。给个能认出来的近似即可。
func resolveLabel(v string) string {
	if !strings.HasPrefix(v, "@") {
		return v
	}
	// 保留后半段，前面加上"系统菜单"提示。
	if i := strings.LastIndex(v, ","); i >= 0 {
		return "系统菜单项（" + v[i+1:] + "）"
	}
	return v
}

// isSystem 判断是不是 Windows 自带的项。
//
// 这些名字是 shell32 等系统 DLL 注册的固定项。
func isSystem(name string) bool {
	switch strings.ToLower(name) {
	case "open", "opennewprocess", "opennewtab", "opennewwindow",
		"explore", "find", "cmd", "powershell", "pintohome",
		"runas", "runasuser", "print", "printto", "edit",
		"new", "delete", "rename", "properties", "copy", "cut",
		"link", "sendto", "anycode", "library location",
		"sharing", "workfolders", "encryptionmenu", "epp",
		"updateencryptionsettings", "pintostartscreen":
		return true
	}
	return false
}

// vendorOf 从键名或显示名猜来源。
func vendorOf(key, label string) string {
	s := strings.ToLower(key + " " + label)
	switch {
	case strings.Contains(s, "quark"):
		return "夸克网盘"
	case strings.Contains(s, "oppo"):
		return "OPPO 互联"
	case strings.Contains(s, "yunshell"), strings.Contains(s, "baidu"), strings.Contains(s, "baidunetdisk"):
		return "百度网盘"
	case strings.Contains(s, "nutstore"):
		return "坚果云"
	case strings.Contains(s, "qing"), strings.Contains(s, "wps"):
		return "WPS"
	case strings.Contains(s, "ima"):
		return "ima 知识库"
	case strings.Contains(s, "workbuddy"):
		return "WorkBuddy"
	case strings.Contains(s, "zcode"):
		return "ZCode"
	case strings.Contains(s, "pycharm"):
		return "PyCharm"
	case strings.Contains(s, "git"):
		return "Git"
	case strings.Contains(s, "wsl"):
		return "WSL"
	case strings.Contains(s, "lenovo"):
		return "联想"
	case strings.Contains(s, "7-zip"):
		return "7-Zip"
	}
	return "其它"
}

// ---------- 隐藏记录 ----------

func loadHidden() map[string]bool {
	out := map[string]bool{}
	k, err := winreg.Open(winreg.CURRENT_USER, backupKey)
	if err != nil {
		return out
	}
	defer k.Close()
	names, err := k.ValueNames()
	if err != nil {
		return out
	}
	for _, n := range names {
		v, err := k.GetString(n)
		if err != nil {
			continue
		}
		var id string
		if err := json.Unmarshal([]byte(v), &id); err == nil {
			out[id] = true
		}
	}
	return out
}

func saveHidden(m map[string]bool) error {
	k, err := winreg.Create(winreg.CURRENT_USER, backupKey)
	if err != nil {
		return err
	}
	defer k.Close()

	// 先清空再写，避免残留已经改回来的条目。
	if names, err := k.ValueNames(); err == nil {
		for _, n := range names {
			_ = k.DeleteValue(n)
		}
	}
	i := 0
	for id := range m {
		b, _ := json.Marshal(id)
		// 用序号做值名，避免 id 里的反斜杠被当成路径分隔符。
		if err := k.SetString(fmt.Sprintf("n%d", i), string(b)); err != nil {
			return err
		}
		i++
	}
	return nil
}
