//go:build windows

package plugin

import (
	"os/exec"
	"syscall"
)

// createNoWindow 让控制台子进程不弹窗：US 常常是从快捷方式或服务里起来的，
// 每装一次插件闪一堆黑框很难看，也没必要。
const createNoWindow = 0x08000000

// hideWindow 在 Windows 上把插件进程藏起来。隐藏窗口只是外观，
// 标准输入输出管道照旧可用。
func hideWindow(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	cmd.SysProcAttr.CreationFlags |= createNoWindow
}
