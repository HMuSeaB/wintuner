// Package tools 发现并列出 SystemTools 目录里的诊断 / 开关类工具。
//
// 存在的理由：这些脚本以前散落在各处，用户总忘记放哪。归集到固定目录后，
// 又多了新问题——目录里十几个文件，双击哪个、那个是干什么的，全靠记。
// 这个包把目录扫成一份带说明的清单，交给界面展示。
//
// 说明文案从哪来：优先读目录里的 索引.md（用户维护的权威版本），
// 读不到再退回内置说明。这样用户改了索引，界面就跟着变。
package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// DefaultRoot 是工具归集的默认位置。
//
// 与用户约定一致：所有系统优化 / 诊断 / 开关类脚本都放这里。
func DefaultRoot() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, "SystemTools")
	}
	return ""
}

// Item 是一个工具条目。
type Item struct {
	// Name 是展示名（不含扩展名，便于阅读）。
	Name string `json:"name"`
	// File 是文件名（含扩展名）。
	File string `json:"file"`
	// Path 是绝对路径。
	Path string `json:"path"`
	// Kind 决定界面上的动作按钮文案：bat / reg / ps1 / exe / doc / other。
	Kind string `json:"kind"`
	// Summary 是一句话说明这个工具干什么。
	Summary string `json:"summary"`
	// Warning 非空表示执行前值得提醒的事情（如"会改注册表""需管理员"）。
	Warning string `json:"warning,omitempty"`
	// Runnable 为 true 表示可以一键运行；false 表示只能打开查看。
	Runnable bool `json:"runnable"`
	// Size 是文件字节数，界面上用来说明"这是个几 KB 的小脚本还是大程序"。
	Size int64 `json:"size"`
	// Group 是所属子目录（顶层文件为空）。
	Group string `json:"group,omitempty"`
	// Companion 为 true 表示这只是个配套脚本（如与 .bat 同名的 .ps1），
	// 真正该双击的是同名 .bat。界面上排在后面并标注出来。
	Companion bool `json:"companion,omitempty"`
}

// ListResult 是一次扫描的结果。
type ListResult struct {
	// Root 是扫描的目录。
	Root string `json:"root"`
	// Items 是发现的工具，已按类别与名称排好序。
	Items []Item `json:"items"`
	// Warnings 收集读目录 / 解析说明时失败的原因。
	// 不能静默吞掉——用户会以为"没有就是没有"。
	Warnings []string `json:"warnings"`
}

// 按扩展名分类
var kindByExt = map[string]string{
	".bat": "bat",
	".cmd": "bat",
	".ps1": "ps1",
	".reg": "reg",
	".exe": "exe",
	".md":  "doc",
	".txt": "doc",
	".json": "doc",
}

// 内置兜底说明。索引里有描述时优先用索引的。
var builtinSummary = map[string]string{
	"网络诊断":    "查清网络到底怎么了：Schannel 吊销检查、出口 IP、Google 地区判定、各站点连通性。",
	"扫启动项":    "列出所有会自己跑起来的地方（注册表、启动文件夹、服务、计划任务、NSP 注入），顺带量 Explorer CPU。",
	"索引":      "工具总目录 —— 这里登记了 SystemTools 下每个工具是干什么的、怎么用。",
	"wintuner":  "本程序。启动项 / 图标角标 / 进程注入 / 右键菜单的开关，外加诊断。",
}

// 需要提醒的动作
var extWarnings = map[string]string{
	".reg": "会导入注册表（通常需要管理员，导入前系统会再确认一次）",
	".exe": "",
}

// List 扫描 root 目录，产出工具清单。
//
// root 为空时用 DefaultRoot()。目录不存在不算错误，返回空清单 + 一条提示。
func List(root string) ListResult {
	res := ListResult{}
	if strings.TrimSpace(root) == "" {
		root = DefaultRoot()
	}
	root = filepath.Clean(root)
	res.Root = root

	if root == "" || root == "." {
		res.Warnings = append(res.Warnings, "无法确定用户目录，找不到 SystemTools 位置")
		return res
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		res.Warnings = append(res.Warnings,
			fmt.Sprintf("读取 %s 失败：%v", root, err))
		return res
	}

	// 索引文件里的说明，按"文件名去扩展名"建索引
	notes := readIndexNotes(root)

	for _, e := range entries {
		if e.IsDir() {
			// 子目录（如「深信服开关」「Explorer-角标开关」）里的脚本也要收，
			// 但只收一层，且跳过隐藏目录
			name := e.Name()
			if strings.HasPrefix(name, ".") {
				continue
			}
			// 目录级说明：索引里写的是 `### 深信服开关\`，
			// 它描述的是整个目录，投给目录里每个脚本。
			groupNote := notes[name]
			subItems := scanSubdir(filepath.Join(root, name), name, notes, groupNote)
			res.Items = append(res.Items, subItems...)
			continue
		}

		item := buildItem(root, e.Name(), "")
		if item == nil {
			continue
		}
		// 索引是用户维护的权威说明，优先于内置兜底
		if s, ok := notes[item.Name]; ok && s != "" {
			item.Summary = s
		}
		res.Items = append(res.Items, *item)
	}

	markCompanions(res.Items)

	// 排序：可运行的排前面，其中配套脚本靠后；然后按类别、名称
	sort.SliceStable(res.Items, func(i, j int) bool {
		a, b := res.Items[i], res.Items[j]
		if a.Runnable != b.Runnable {
			return a.Runnable
		}
		if a.Companion != b.Companion {
			return !a.Companion
		}
		if a.Kind != b.Kind {
			return kindOrder(a.Kind) < kindOrder(b.Kind)
		}
		return a.Name < b.Name
	})

	if len(res.Items) == 0 && len(res.Warnings) == 0 {
		res.Warnings = append(res.Warnings, "目录里没有发现可用的工具")
	}
	return res
}

// markCompanions 把"同名的 .ps1 是 .bat 的配套脚本"这件事标出来。
//
// 背景：用户习惯双击 .bat，而它只是调用同名 .ps1 的壳。
// 两个都列出来会让人以为有两个工具，但直接隐藏 .ps1 又会让
// 想单独看/改脚本的人找不到——所以标记而不是删除。
func markCompanions(items []Item) {
	// 按 (目录, 去扩展名的名字) 分组
	type key struct{ dir, base string }
	hasBat := map[key]bool{}
	for _, it := range items {
		if it.Kind == "bat" {
			hasBat[key{filepath.Dir(it.Path), strings.TrimSuffix(it.File, filepath.Ext(it.File))}] = true
		}
	}
	for i := range items {
		it := items[i]
		if it.Kind != "ps1" {
			continue
		}
		k := key{filepath.Dir(it.Path), strings.TrimSuffix(it.File, filepath.Ext(it.File))}
		if hasBat[k] {
			items[i].Companion = true
		}
	}
}

// scanSubdir 扫描一层子目录里的工具。
//
// groupNote 是该目录在索引里的说明，会作为目录内脚本的兜底描述
// （脚本自己没有独立条目时用），并带上"关/开"的方向。
func scanSubdir(dir, group string, notes map[string]string, groupNote string) []Item {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []Item
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		item := buildItem(dir, e.Name(), group)
		if item == nil {
			continue
		}
		// 子目录条目的索引键是纯文件名（如「1-关闭深信服注入」）
		plain := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
		if s, ok := notes[plain]; ok && s != "" {
			item.Summary = s
		} else if groupNote != "" && item.Runnable {
			// 用目录说明 + 方向标识（文件名前缀 1- 关 / 2- 开）。
			//
			// 只给可运行的脚本继承：目录里的 .txt/.md 是记录或说明材料
			// （如"0-原始角标清单.txt"），把"删掉云同步角标"安在它们头上
			// 会让人以为点它就会删——实际不会。
			item.Summary = groupNote + directionHint(plain)
		}
		out = append(out, *item)
	}
	return out
}

// directionHint 从命名前缀推断这是"关闭"还是"恢复"的那一半。
//
// 约定是成对脚本用 `1-` 关、`2-` 开（见索引第三节）。
// 猜测失败就返回空串——宁可没有提示，也不要给个错的。
func directionHint(name string) string {
	switch {
	case strings.HasPrefix(name, "1-"), strings.Contains(name, "关闭"), strings.Contains(name, "禁用"):
		return "（这一半是关）"
	case strings.HasPrefix(name, "2-"), strings.Contains(name, "恢复"), strings.Contains(name, "启用"):
		return "（这一半是开）"
	}
	return ""
}

// buildItem 把目录项转成 Item；不是工具类型的返回 nil。
func buildItem(dir, filename, group string) *Item {
	ext := strings.ToLower(filepath.Ext(filename))
	kind, ok := kindByExt[ext]
	if !ok {
		return nil
	}
	full := filepath.Join(dir, filename)

	info, err := os.Stat(full)
	if err != nil {
		return nil
	}

	base := strings.TrimSuffix(filename, filepath.Ext(filename))
	display := base
	if group != "" {
		display = group + " / " + base
	}

	item := &Item{
		Name:     display,
		File:     filename,
		Path:     full,
		Kind:     kind,
		Group:    group,
		Runnable: kind != "doc",
		Size:     info.Size(),
	}

	// 说明：先查内置表（按去扩展名的纯名字查，带组名要剥掉）
	lookupKey := base
	if s, ok := builtinSummary[lookupKey]; ok {
		item.Summary = s
	}
	// 记录类文件（.txt/.md）没有独立说明时，给一句中性的，
	// 免得界面上显示成"（索引里未登记说明）"让人以为出错了。
	if item.Summary == "" && kind == "doc" {
		item.Summary = "记录文件，供查阅（点「打开」用默认程序查看）"
	}
	if w, ok := extWarnings[ext]; ok && w != "" {
		item.Warning = w
	}
	return item
}

// readIndexNotes 从 索引.md 里抠出每个工具的说明。
//
// 索引的格式是 `### 名字.bat（双击运行）` 后面跟一段 `- **干什么**：...`。
// 这里只做够用的解析，不追求完整的 Markdown 支持——目标是让用户改了索引
// 界面上就能看到，而不是做一个 Markdown 渲染器。
func readIndexNotes(root string) map[string]string {
	out := map[string]string{}
	for _, name := range []string{"索引.md", "INDEX.md"} {
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			continue
		}
		parseIndex(string(data), out)
		break
	}
	return out
}

// parseIndex 从索引正文里抽出 "工具名 -> 一句话说明"。
func parseIndex(text string, out map[string]string) {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")

	var curKey string
	var curDesc string
	flush := func() {
		if curKey != "" && curDesc != "" {
			out[curKey] = curDesc
		}
		curKey, curDesc = "", ""
	}

	for _, raw := range lines {
		line := strings.TrimSpace(raw)

		// 章节标题：### 网络诊断.bat（双击运行）
		if strings.HasPrefix(line, "### ") {
			flush()
			title := strings.TrimSpace(strings.TrimPrefix(line, "### "))
			// 去掉尾部括号说明
			if i := strings.Index(title, "（"); i > 0 {
				title = title[:i]
			}
			if i := strings.Index(title, "("); i > 0 {
				title = title[:i]
			}
			title = strings.TrimSpace(title)
			// 去掉反斜杠（目录型条目写成 `深信服开关\`）
			title = strings.TrimSuffix(title, `\`)
			// 去掉 ` 反引号包裹
			title = strings.Trim(title, "`")
			curKey = strings.TrimSuffix(title, filepath.Ext(title))
			continue
		}

		if curKey == "" {
			continue
		}
		// 说明行：- **干什么**：xxx
		if strings.HasPrefix(line, "- **干什么**") || strings.HasPrefix(line, "- **作用**") {
			d := line
			if i := strings.Index(d, "："); i >= 0 {
				d = d[i+len("："):]
			} else if i := strings.Index(d, ":"); i >= 0 {
				d = d[i+1:]
			}
			curDesc = strings.TrimSpace(d)
		}
	}
	flush()
}

// kindOrder 决定同类型内部的排序优先级。
func kindOrder(kind string) int {
	switch kind {
	case "bat":
		return 0
	case "exe":
		return 1
	case "ps1":
		return 2
	case "reg":
		return 3
	default:
		return 8
	}
}
