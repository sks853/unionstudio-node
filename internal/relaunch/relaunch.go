// Package relaunch 用独立进程完成自重启。
//
// 做法是两层：主进程要重启时，先把自己复制成一个「看护进程」，参数里带上
// 旧进程 PID、监听地址和延迟时间；主进程随即退出，看护进程等端口空闲后
// 再按原参数拉起新实例，拉起完自己也退出。看护进程只做一次看守与启动，
// 不常驻、不留后台循环。
package relaunch

import (
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"strconv"
	"time"
)

// WatchdogArgs 是看护进程的内置参数名，避免和业务参数冲突。
const (
	flagWatchPID   = "-watch-pid"
	flagWatchAddr  = "-watch-addr"
	flagWatchDelay = "-watch-delay"
)

// Watchdog 看护一次重启：等旧进程让出监听端口，延迟若干秒后拉起新实例。
// args 是原样传给新实例的参数（不含看护参数）。
func Watchdog(pid int, addr string, delay time.Duration, args []string) error {
	log.Printf("[restart] 看护进程已启动，等待旧进程（PID %d）退出", pid)

	if addr != "" {
		deadline := time.Now().Add(90 * time.Second)
		for time.Now().Before(deadline) {
			conn, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
			if err != nil {
				break // 端口已释放
			}
			conn.Close()
			time.Sleep(300 * time.Millisecond)
		}
	} else {
		// 拿不到监听地址时退化为固定等待，宁可慢一点也不要抢端口。
		time.Sleep(3 * time.Second)
	}

	log.Printf("[restart] 等待 %s 后拉起新实例", delay)
	time.Sleep(delay)

	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("定位可执行文件失败: %w", err)
	}
	cmd := exec.Command(exe, args...)
	if wd, err := os.Getwd(); err == nil {
		cmd.Dir = wd
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("拉起新实例失败: %w", err)
	}
	log.Printf("[restart] 已拉起新实例，PID %d，看护结束", cmd.Process.Pid)
	// 看一眼新实例是否真的开始监听：起不来（端口被占、配置崩了）时至少留下痕迹，
	// 否则重启就等于「悄悄把服务关掉」。
	if addr != "" && !waitListening(addr, 20*time.Second) {
		log.Printf("[restart] 警告：新实例 20 秒内没有在 %s 上监听，请检查进程输出", addr)
	}
	return nil
}

// waitListening 等到监听地址可连接为止。
func waitListening(addr string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
		if err == nil {
			conn.Close()
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return false
}

// Spawn 启动看护进程。调用方拿到 nil 后应当尽快退出，把端口让出来。
func Spawn(addr string, delay time.Duration, args []string) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("定位可执行文件失败: %w", err)
	}
	child := []string{
		flagWatchPID, strconv.Itoa(os.Getpid()),
		flagWatchAddr, addr,
		flagWatchDelay, strconv.Itoa(int(delay.Seconds())),
		"--",
	}
	child = append(child, args...)

	cmd := exec.Command(exe, child...)
	if wd, err := os.Getwd(); err == nil {
		cmd.Dir = wd
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动看护进程失败: %w", err)
	}
	return nil
}
