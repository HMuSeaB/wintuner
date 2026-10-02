// Package ctxmenu 管理资源管理器的右键菜单。
//
// 分两件互相独立的事：
//  1. 菜单**样式**——旧版完整菜单 vs Win11 默认菜单（要点"显示更多选项"那种）。
//     实现在 style_windows.go。
//  2. 菜单**内容**——扫描并隐藏/还原具体的菜单项。
//     实现在 ctxmenu_windows.go。
//
// 之所以分开：前者改的是一个 CLSID 的值（影响整个菜单的呈现），
// 后者改的是各项的 LegacyDisable（影响某一项出不出现）。
// 用户想"恢复完整菜单"和想"把某个软件从菜单里去掉"是两件事。
package ctxmenu

// Style 是右键菜单的显示样式。
type Style string

const (
	// StyleDefault 是 Win11 默认样式：常用项在上，其余收在"显示更多选项"里。
	StyleDefault Style = "default"
	// StyleClassic 是旧版完整菜单：所有项直接列出来。
	StyleClassic Style = "classic"
)

// StyleState 说明当前样式，以及每个作用域的开关状态。
type StyleState struct {
	// Current 是综合判断出来的当前样式。
	Current Style `json:"current"`
	// Classic 为 true 表示正在用旧版完整菜单。
	Classic bool `json:"classic"`
	// HKCU / HKLM 分别记录两个作用域是否被设置过。
	//
	// 分开报是有意的：改 HKLM 会影响这台机器上的**所有用户**，
	// 这是个需要用户明确同意的边界，工具不该默认替他们决定。
	HKCU bool `json:"hkcu"`
	HKLM bool `json:"hklm"`
}

// Item 是一条右键菜单项。
type Item struct {
	// ID 是注册表子键名，也是操作的句柄。
	ID string `json:"id"`
	// Label 是菜单上显示的文字。
	Label string `json:"label"`
	// Where 说明它出现在哪：文件夹上 / 空白处。
	Where string `json:"where"`
	// Scope 是注册位置（当前用户 / 所有用户）。
	Scope string `json:"scope"`
	// Vendor 是从名字或命令里看出来的来源。
	Vendor string `json:"vendor"`
	// System 为 true 表示是 Windows 自带的（cmd、PowerShell、打开…）。
	System bool `json:"system"`
	// Enabled 为 false 表示已被本工具隐藏。
	Enabled bool `json:"enabled"`
	// Command 是它实际要执行的命令，供用户辨认。
	Command string `json:"command"`
}
