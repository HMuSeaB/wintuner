//go:build windows

package netdiag

import (
	"os/exec"
	"syscall"
)

// createNoWindow 让子进程不弹控制台窗口。
//
// 界面是从浏览器触发的，诊断要调好几次 curl；不隐藏的话
// 每调一次就闪一个黑窗口，十几秒里能闪十几次。
const createNoWindow = 0x08000000

func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow,
	}
}
