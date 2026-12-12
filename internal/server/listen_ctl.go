package server

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"

	"unionstudionode/internal/listen"
	"unionstudionode/internal/store"
)

// 管理面板与对外服务各占一个监听：
//
//	admin_listen  面板与 /api，常驻，不随开关变化
//	listen        对外服务（/v1 与面板），可以按开关停掉
//
// 所以「停止监听」只关对外那个，面板照旧能打开，从面板上再打开即可。

// handleV1OnAdmin 说明推理请求为什么不在这里：管理端口不转发。
func (s *Server) handleV1OnAdmin(w http.ResponseWriter, r *http.Request) {
	if addr := s.currentAddr(); addr != "" {
		writeErr(w, http.StatusNotFound, "v1_not_here",
			"这个端口只提供管理面板，推理请求请发到 "+addr)
		return
	}
	writeErr(w, http.StatusServiceUnavailable, "service_stopped",
		"对外服务当前已停止，可在面板上打开后再调用")
}

// adminAddr 返回管理面板此刻实际监听的地址。
func (s *Server) adminAddr() string {
	if s.als == nil {
		return ""
	}
	return s.als.Addr()
}

// PauseService 停掉对外服务监听。管理面板不受影响。
func (s *Server) PauseService() error {
	if s.ls == nil {
		return errors.New("当前进程未启用监听控制")
	}
	return s.ls.Stop()
}

// ResumeService 按配置文件里的 listen 重新打开对外服务。
func (s *Server) ResumeService() (string, error) {
	if s.ls == nil {
		return "", errors.New("当前进程未启用监听控制")
	}
	if s.ls.Listening() {
		return s.ls.Addr(), nil
	}
	addr := strings.TrimSpace(s.st.Snapshot().Listen)
	if addr == "" {
		addr = store.DefaultListen
	}
	// 和管理端口撞上时顺延一个端口，别把面板顶掉。
	if s.als != nil && sameBind(addr, s.als.Addr()) {
		addr = shiftPort(addr, 1)
	}
	if err := s.ls.Start(addr); err != nil {
		return "", fmt.Errorf("无法监听 %s：%v", addr, err)
	}
	return s.ls.Addr(), nil
}

// sameBind 判断两个地址是否落在同一个绑定目标上。
func sameBind(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return listen.SameAddr(a, b)
}

// shiftPort 把地址的端口加 n，主机保持不变。
func shiftPort(addr string, n int) string { return listen.ShiftPort(addr, n) }

// hostIP 把主机字面量转成 IP，localhost 与空串分别按回环、全网卡处理。
func hostIP(h string) net.IP {
	switch strings.ToLower(h) {
	case "localhost":
		return net.IPv4(127, 0, 0, 1)
	case "":
		return net.IPv4zero
	}
	return net.ParseIP(h)
}
