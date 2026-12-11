// Package listen 管理 HTTP 监听的生命周期，支持在进程不退出、连接不断的前提下
// 切换监听地址。
//
// 切换的顺序是「先起新的、再关旧的」：新地址绑定失败时旧监听完全不受影响，
// 调用方拿到错误就地重试即可，不会出现端口已经放了、新端口又绑不上导致彻底失联。
package listen

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 关闭旧监听时给在飞请求留的排空时间。
const drainTimeout = 5 * time.Second

// Server 持有一组「监听器 + http.Server」，可按需整体替换。
type Server struct {
	handler http.Handler

	mu   sync.Mutex
	srv  *http.Server
	ln   net.Listener
	addr string
}

// New 用给定的 handler 构造，构造时不监听。
func New(h http.Handler) *Server {
	return &Server{handler: h}
}

// Start 首次监听。已经监听时直接返回错误，避免调用方误用。
func (s *Server) Start(addr string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln != nil {
		return errors.New("已经在监听 " + s.addr)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	s.serveLocked(ln)
	return nil
}

// Swap 切到新地址。新地址与当前一致时不做任何事。
// 新地址绑定失败返回错误，当前监听保持原样。
func (s *Server) Swap(addr string) error {
	s.mu.Lock()
	if s.ln != nil && sameAddr(s.addr, addr) {
		s.mu.Unlock()
		return nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	old := s.srv
	s.serveLocked(ln)
	s.mu.Unlock()

	if old != nil {
		// 旧监听上可能还有请求在跑（包括发起这次切换的那个），排空后再彻底关闭。
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
			defer cancel()
			_ = old.Shutdown(ctx)
		}()
	}
	return nil
}

// Addr 返回当前实际监听地址；未监听时返回空串。
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addr
}

// Listening 表示当前是否在监听。
func (s *Server) Listening() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ln != nil
}

// Stop 关闭监听并排空连接。
func (s *Server) Stop() error {
	s.mu.Lock()
	srv := s.srv
	s.ln = nil
	s.srv = nil
	addr := s.addr
	s.addr = ""
	s.mu.Unlock()
	if srv == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()
	err := srv.Shutdown(ctx)
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	_ = addr
	return err
}

// serveLocked 起一个新的 http.Server 接管 listener，调用方需持有锁。
func (s *Server) serveLocked(ln net.Listener) {
	srv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 15 * time.Second,
		// 不设 WriteTimeout：流式响应可能持续数分钟。
		// 空闲长连接给个上界，避免堆积的半开连接一直占着。
		IdleTimeout: 120 * time.Second,
	}
	s.srv = srv
	s.ln = ln
	s.addr = ln.Addr().String()
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			// 监听异常退出没有别的恢复手段，记日志比静默死掉好。
			log.Printf("[listen] 服务退出: %v", err)
		}
	}()
}

// SameAddr 判断两个监听地址是否指向同一个绑定目标。
// 启动时要拿它确认管理端口与对外端口没配成同一个。
func SameAddr(a, b string) bool { return sameAddr(a, b) }

// ShiftPort 把地址的端口加 n，主机保持不变；用于端口撞车时顺延一位。
func ShiftPort(addr string, n int) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	v, err := strconv.Atoi(port)
	if err != nil {
		return addr
	}
	v += n
	if v > 65535 {
		v = 1
	}
	return net.JoinHostPort(host, strconv.Itoa(v))
}

// sameAddr 比较两个监听地址是否指向同一个绑定目标。
// 监听器报出来的是解析后的地址（localhost 会变成 127.0.0.1 或 ::1），
// 所以不能只比字符串，否则每次保存都会白白重绑一次。
func sameAddr(a, b string) bool {
	if a == b {
		return true
	}
	ha, pa, err1 := net.SplitHostPort(a)
	hb, pb, err2 := net.SplitHostPort(b)
	if err1 != nil || err2 != nil || pa != pb {
		return false
	}
	return sameHost(ha, hb)
}

func sameHost(a, b string) bool {
	if strings.EqualFold(a, b) {
		return true
	}
	ia := hostIP(a)
	ib := hostIP(b)
	return ia != nil && ib != nil && ia.Equal(ib)
}

// hostIP 把 host 字面量转成 IP；localhost 直接当回环处理，不做 DNS 查询。
func hostIP(h string) net.IP {
	switch strings.ToLower(h) {
	case "localhost":
		return net.IPv4(127, 0, 0, 1)
	case "":
		return net.IPv4zero
	}
	return net.ParseIP(h)
}
