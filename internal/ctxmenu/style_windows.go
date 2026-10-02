//go:build windows

package ctxmenu

import (
	"fmt"
	"strings"

	"github.com/HMuSeaB/wintuner/internal/winreg"
)

// classicMenuCLSID 是"旧版完整菜单"的开关所在。
//
// 原理：Win11 的"显示更多选项"是一层新加的菜单实现。给这个 CLSID 的
// InprocServer32 赋一个空值，Explorer 就加载不到新实现、回退到老的完整菜单。
// 这是微软自己留的兼容开关（Sordum 的 W11ClassicMenu 就是用它），
// 不是什么漏洞或绕过手段。
//
// 删掉那个值就恢复原状，不动任何文件——所以这个开关是完全可逆的。
const classicMenuCLSID = `{86ca1aa0-34aa-4e8b-a509-50c905bae2a2}`

// classicMenuPath 是那个 CLSID 下 InprocServer32 的完整路径。
func classicMenuPath() string {
	return `SOFTWARE\Classes\CLSID\` + classicMenuCLSID + `\InprocServer32`
}

// scopeStyle 是一个作用域（HKCU / HKLM）下的样式状态。
type scopeStyle struct {
	Root winreg.Root
	// KeyClassName 用于报错时告诉用户改的是哪。
	KeyClassName string
}

var (
	scopeHKCU = scopeStyle{winreg.CURRENT_USER, "当前用户"}
	scopeHKLM = scopeStyle{winreg.LOCAL_MACHINE, "所有用户"}
)

// ReadStyle 读取当前样式。
//
// 判定规则：任一作用域被设成就算旧版菜单。这与实际行为一致——
// 旧版菜单只要在 HKCU 生效就够了，HKLM 有没有被设都不影响当前用户的观感。
func ReadStyle() (StyleState, error) {
	st := StyleState{Current: StyleDefault}

	hkcu, err := isClassic(scopeHKCU)
	if err != nil {
		return st, err
	}
	st.HKCU = hkcu

	// HKLM 读不到不算错：它可能没被改过，也可能这台机器不让读。
	// 这种情况如实返回 false，让界面显示"所有用户：未设置"。
	hklm, err := isClassic(scopeHKLM)
	if err == nil {
		st.HKLM = hklm
	}

	st.Classic = hkcu || hklm
	if st.Classic {
		st.Current = StyleClassic
	}
	return st, nil
}

// isClassic 判断某个作用域下是否启用了旧版菜单。
//
// 键存在但值为空 = 启用；键不存在 = 没启用。
// 键存在且有值（比如 Windows.UI.FileExplorer.dll）= 系统原状，也没启用。
func isClassic(sc scopeStyle) (bool, error) {
	k, err := winreg.Open(sc.Root, classicMenuPath())
	if err != nil {
		// 读不到就当"没启用"。这是保守的一侧：
		// 误报成未启用只是多显示一句"当前是 Win11 默认菜单"。
		return false, nil
	}
	defer k.Close()

	v, err := k.GetString("")
	if err != nil {
		// 键存在但没有字符串默认值 —— 也不是启用状态。
		return false, nil
	}
	return v == "", nil
}

// SetStyle 设置菜单样式。
//
// allUsers 为 true 时会同时处理 HKLM。**改 HKLM 需要管理员权限**，
// 而且会影响这台机器上的所有用户——所以界面上必须让用户明确勾选，
// 不能默认替他们决定。
//
// allUsers 为 false 时**绝不碰 HKLM**。这是从实测学到的：
// 早先的版本会去"清理"HKLM，结果非管理员用户选了「仅当前用户」
// 也照样失败——因为清理同样需要权限。范围选择的语义必须是
// "我只动我说的那个范围"，而不是"其它范围我也顺手收拾一下"。
func SetStyle(style Style, allUsers bool) error {
	if !allUsers {
		return setScope(scopeHKCU, style == StyleClassic)
	}
	if err := setScope(scopeHKCU, style == StyleClassic); err != nil {
		return err
	}
	return setScope(scopeHKLM, style == StyleClassic)
}

func setScope(sc scopeStyle, on bool) error {
	k, err := winreg.Create(sc.Root, classicMenuPath())
	if err != nil {
		if isAccessDenied(err) {
			return fmt.Errorf("改「%s」范围需要管理员权限：请以管理员身份重新运行 wintuner", sc.KeyClassName)
		}
		return fmt.Errorf("改「%s」范围失败: %w", sc.KeyClassName, err)
	}
	defer k.Close()

	if on {
		// 空字符串就是"启用旧版菜单"的信号。
		if err := k.SetString("", ""); err != nil {
			return fmt.Errorf("写入「%s」范围失败: %w", sc.KeyClassName, err)
		}
		return nil
	}

	// 关掉 = 删掉那个键。
	//
	// 只删 InprocServer32 这一层，CLSID 本身留着——那是 Windows 自己的键，
	// 删它没必要也没好处。
	if err := winreg.DeleteTree(sc.Root, classicMenuPath()); err != nil {
		// 键本来就不存在，等于已经是关的。
		return nil
	}
	return nil
}

// isAccessDenied 判断错误是不是权限不足。
func isAccessDenied(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "Access is denied") || strings.Contains(s, "拒绝访问")
}
