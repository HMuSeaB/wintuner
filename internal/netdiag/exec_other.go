//go:build !windows

package netdiag

import "os/exec"

// hideWindow 在非 Windows 上不需要什么特别处理。
func hideWindow(cmd *exec.Cmd) {}
