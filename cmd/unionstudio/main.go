// UnionStudio 把多台上游推理实例聚合成一个 OpenAI 兼容端点。
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"unionstudio/internal/journal"
	"unionstudio/internal/relaunch"
	"unionstudio/internal/router"
	"unionstudio/internal/server"
	"unionstudio/internal/store"
)

// 由构建脚本通过 -ldflags 注入，源码里保持可运行的占位值。
var (
	version   = "dev"
	commit    = "none"
	buildTime = "unknown"
)

// watchInterval 是配置文件外部改动的轮询间隔。
const watchInterval = time.Second

// restartDelay 是重启时旧进程退出到新进程启动之间的间隔。
// -watch-delay 的默认值也取自这里，两边不会各写一个数字。
const restartDelay = 5 * time.Second

func main() {
	var (
		listen     = flag.String("listen", "", "监听地址，留空则用配置文件中的值")
		configPath = flag.String("config", "config.json", "配置文件路径")
		showVer    = flag.Bool("version", false, "打印版本并退出")
		watchPID   = flag.Int("watch-pid", 0, "内部：重启看护进程要等待的旧进程 PID")
		watchAddr  = flag.String("watch-addr", "", "内部：等待释放的监听地址")
		watchDelay = flag.Int("watch-delay", int(restartDelay/time.Second), "内部：旧进程退出后等待多少秒再拉起")
	)
	flag.Parse()

	if *showVer {
		fmt.Printf("unionstudio %s\ncommit: %s\nbuilt:  %s\n", version, commit, buildTime)
		return
	}

	log.SetFlags(log.Ltime)
	log.SetPrefix("[union] ")

	// 看护模式：只等端口释放、延迟几秒、拉起新实例，然后自己退出。
	if *watchPID > 0 {
		if err := relaunch.Watchdog(*watchPID, *watchAddr, time.Duration(*watchDelay)*time.Second, flag.Args()); err != nil {
			log.Fatalf("重启看护失败: %v", err)
		}
		return
	}

	st, err := store.Load(*configPath)
	if err != nil {
		log.Fatalf("加载配置失败: %v", err)
	}
	cfg := st.Snapshot()
	addr := cfg.Listen
	if *listen != "" {
		addr = *listen
	}
	if addr == "" {
		addr = store.DefaultListen
	}

	jr, err := journal.Open(cfg.Log.Dir, cfg.Log.MaxBody(), cfg.Log.KeepDays, cfg.Log.Enabled)
	if err != nil {
		log.Printf("日志初始化失败（降级为关闭）: %v", err)
		jr, _ = journal.Open(cfg.Log.Dir, cfg.Log.MaxBody(), cfg.Log.KeepDays, false)
	}
	defer jr.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 配置变化（无论是面板改的还是手改文件的）都会重新配置日志器。
	st.OnChange(func(c *store.Config, cause error) {
		if cause != nil {
			log.Printf("外部配置非法，已回滚: %v", cause)
		}
		jr.Configure(c.Log.Enabled, c.Log.Dir, c.Log.MaxBody(), c.Log.KeepDays)
	})
	st.Watch(ctx, watchInterval)

	rt := router.New(st)
	rt.Start(ctx)
	rt.ProbeAll(ctx)

	app := server.New(st, rt, jr, version)
	app.SetAddr(addr)               // 状态页显示真正监听在哪，-listen 覆盖时不会撒谎
	app.SetBuild(commit, buildTime) // 导出配置时把构建信息一起写进文件
	// 面板里的「停止」：走与 Ctrl+C 相同的退出路径，连接排空后进程才结束。
	app.SetStop(func() {
		log.Printf("[stop] 收到停止请求")
		stop()
	})
	// 面板里的「重启」：拉起看护进程后立刻退出，不管在飞请求；
	// 配置已原子落盘，日志队列先冲掉，剩下的由看护进程按原参数拉起新实例。
	app.SetRestart(func() {
		log.Printf("[restart] 收到重启请求，启动看护进程后退出")
		jr.Close()
		if err := relaunch.Spawn(addr, restartDelay, os.Args[1:]); err != nil {
			log.Printf("[restart] 看护进程启动失败，放弃重启: %v", err)
			return
		}
		os.Exit(0)
	})

	srv := &http.Server{
		Addr:              addr,
		Handler:           app.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		// 不设 WriteTimeout：流式响应可能持续数分钟。
		// 空闲长连接给个上界，避免堆积的半开连接一直占着。
		IdleTimeout: 120 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	log.Printf("UnionStudio %s 启动，监听 %s，配置 %s，日志 %v", version, addr, *configPath, cfg.Log.Enabled)
	if !isLoopbackAddr(addr) {
		log.Printf("注意：监听在 %s 不是本机回环地址，而管理接口（改配置、重启、上游密钥）没有鉴权，"+
			"只应在可信网络里这样部署", addr)
	}
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("服务退出: %v", err)
	}
	log.Print("已停止")
}

// isLoopbackAddr 判断监听地址是否只对本机开放。
func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "" {
		return false // 空 host 等于监听全部网卡
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
