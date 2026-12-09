// UnionStudio 把多台上游推理实例聚合成一个 OpenAI 兼容端点。
package main

import (
	"context"
	"embed"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"unionstudio/internal/journal"
	"unionstudio/internal/router"
	"unionstudio/internal/server"
	"unionstudio/internal/store"
)

//go:embed web
var webFS embed.FS

// 由构建脚本通过 -ldflags 注入，源码里保持可运行的占位值。
var (
	version   = "dev"
	commit    = "none"
	buildTime = "unknown"
)

// watchInterval 是配置文件外部改动的轮询间隔。
const watchInterval = time.Second

func main() {
	var (
		listen     = flag.String("listen", "", "监听地址，留空则用配置文件中的值")
		configPath = flag.String("config", "config.json", "配置文件路径")
		showVer    = flag.Bool("version", false, "打印版本并退出")
	)
	flag.Parse()

	if *showVer {
		fmt.Printf("unionstudio %s\ncommit: %s\nbuilt:  %s\n", version, commit, buildTime)
		return
	}

	log.SetFlags(log.Ltime)
	log.SetPrefix("[union] ")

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

	jr, err := journal.Open(cfg.Log.Dir, cfg.Log.MaxBodyBytes, cfg.Log.KeepDays, cfg.Log.Enabled)
	if err != nil {
		log.Printf("日志初始化失败（降级为关闭）: %v", err)
		jr, _ = journal.Open(cfg.Log.Dir, cfg.Log.MaxBodyBytes, cfg.Log.KeepDays, false)
	}
	defer jr.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 配置变化（无论是面板改的还是手改文件的）都会重新配置日志器。
	st.OnChange(func(c *store.Config, cause error) {
		if cause != nil {
			log.Printf("外部配置非法，已回滚: %v", cause)
		}
		jr.Configure(c.Log.Enabled, c.Log.Dir, c.Log.MaxBodyBytes, c.Log.KeepDays)
	})
	st.Watch(ctx, watchInterval)

	rt := router.New(st)
	rt.Start(ctx)
	rt.ProbeAll(ctx)

	srv := &http.Server{
		Addr:              addr,
		Handler:           server.New(st, rt, jr, version, webFS).Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		// 不设 WriteTimeout：流式响应可能持续数分钟。
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	log.Printf("UnionStudio %s 启动，监听 %s，配置 %s，日志 %v", version, addr, *configPath, cfg.Log.Enabled)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("服务退出: %v", err)
	}
	log.Print("已停止")
}
