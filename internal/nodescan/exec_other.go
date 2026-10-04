//go:build !windows

package nodescan

import "os/exec"

// applyHideWindow 在非 Windows 上不需要特别处理。
func applyHideWindow(cmd *exec.Cmd) {}
