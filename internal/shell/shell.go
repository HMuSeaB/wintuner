// Package shell 用系统资源管理器打开目录、或在其中定位一个文件。
//
// 与 browser 包分开：那个负责开浏览器，这个负责开文件管理器。
// 两者都要调外部程序，但目的和行为不同，混在一起容易写错。
package shell

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// OpenDir 用资源管理器打开一个目录。
func OpenDir(dir string) error {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return fmt.Errorf("路径为空")
	}
	// 允许用户手输路径，这里做一次清理，避免把 "..\.." 之类原样传下去。
	dir = filepath.Clean(dir)

	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("目录不存在或无法访问：%s", dir)
	}
	if !info.IsDir() {
		// 给的是文件就打开它所在的目录，这比报错有用。
		return RevealFile(dir)
	}
	return openDir(dir)
}

// RevealFile 打开文件所在目录，并选中该文件。
//
// 选中是重点：目录里几十个文件，只把目录打开等于让用户自己找。
func RevealFile(path string) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return fmt.Errorf("路径为空")
	}
	path = filepath.Clean(path)

	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("文件不存在或无法访问：%s", path)
	}
	return revealInExplorer(path)
}

// RunFile 用系统默认方式执行一个文件。
//
// 主要给 .bat / .cmd / .reg / .ps1 这类工具脚本用：走 ShellExecute，
// 行为等同于在资源管理器里双击。与 OpenDir 分开是因为语义不同——
// 那个是"去看看"，这个是"去执行"。
//
// 会做两层防护：
//   - 路径必须在允许的根目录下（allowedRoots 非空时生效），避免界面被
//     诱导去执行任意路径；
//   - 只放行可执行的脚本 / 注册表类型，其它一律拒绝。
func RunFile(path string, allowedRoots []string) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return fmt.Errorf("路径为空")
	}
	abs, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return fmt.Errorf("路径无法解析：%s", path)
	}

	if _, err := os.Stat(abs); err != nil {
		return fmt.Errorf("文件不存在或无法访问：%s", abs)
	}

	if !IsRunnableExt(abs) {
		return fmt.Errorf("不支持执行该类型的文件：%s", filepath.Base(abs))
	}

	if len(allowedRoots) > 0 && !withinAnyRoot(abs, allowedRoots) {
		return fmt.Errorf("该路径不在受信任的目录下，已拒绝执行")
	}

	return runFile(abs)
}

// runnableExts 是可执行 / 可导入的工具脚本类型。
//
// 只列这些是有意的：调用方能传任意路径时，白名单比黑名单安全得多。
var runnableExts = []string{".bat", ".cmd", ".ps1", ".reg", ".exe"}

// IsRunnableExt 判断扩展名是否在允许执行的清单里。
func IsRunnableExt(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	for _, e := range runnableExts {
		if ext == e {
			return true
		}
	}
	return false
}

// withinAnyRoot 判断一个绝对路径是否落在给定的任一目录下。
//
// 比较前统一转小写：Windows 路径大小写不敏感，不转的话
// "C:\Tools" 会匹配不上 "c:\tools\...".
func withinAnyRoot(abs string, roots []string) bool {
	low := strings.ToLower(abs)
	for _, r := range roots {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		rootAbs, err := filepath.Abs(filepath.Clean(r))
		if err != nil {
			continue
		}
		rootLow := strings.ToLower(rootAbs)
		// 加分隔符，避免 C:\Tool 误匹配 C:\Toolbox
		if !strings.HasSuffix(rootLow, string(filepath.Separator)) {
			rootLow += string(filepath.Separator)
		}
		if strings.HasPrefix(low, rootLow) {
			return true
		}
	}
	return false
}
