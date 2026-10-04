//go:build windows

package nodescan

import (
	"os/exec"
	"syscall"
)

// createNoWindow 让子进程不弹控制台窗口。
//
// 扫 60 个节点，每个要跑 3 次 curl；不隐藏的话会闪 180 次黑窗口。
const createNoWindow = 0x08000000

func applyHideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow,
	}
}
