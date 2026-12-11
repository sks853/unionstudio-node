//go:build !windows

package plugin

import "os/exec"

// hideWindow 在非 Windows 平台上无需处理：子进程继承当前会话即可。
func hideWindow(cmd *exec.Cmd) {}
