// Package ctxmenu 管理资源管理器的右键菜单项。
//
// 只处理"静态菜单项"（HKCR\...\shell 下的子键），不碰 shellex
// 里的 COM 处理程序——后者是 DLL，动它风险高得多，
// 而且大部分右键菜单的"噪音"都来自静态项。
package ctxmenu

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
