// UnionStudioNode 把多台上游推理实例聚合成一个 OpenAI 兼容端点。
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"unionstudionode/internal/journal"
	netlisten "unionstudionode/internal/listen"
	"unionstudionode/internal/plugin"
	"unionstudionode/internal/relaunch"
	"unionstudionode/internal/router"
	"unionstudionode/internal/server"
	"unionstudionode/internal/store"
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
		fmt.Printf("unionstudionode %s\ncommit: %s\nbuilt:  %s\n", version, commit, buildTime)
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

	// 插件目录跟配置文件放在一起：搬机器时把 plugins/ 与配置文件一起拷过去即可。
	// 一律取绝对路径：相对路径会让插件进程的工作目录与可执行文件路径互相打架。
	pluginRoot := filepath.Join(filepath.Dir(*configPath), "plugins")
	if abs, err := filepath.Abs(pluginRoot); err == nil {
		pluginRoot = abs
	}
	// 扫描要逐个起进程探测，放到后台做，别挡住监听。
	pm := plugin.New(pluginRoot, st)
	go func() {
		pctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		if err := pm.Reload(pctx); err != nil {
			log.Printf("[插件] 扫描 %s 失败: %v", pm.Root(), err)
		} else {
			log.Printf("[插件] 已扫描 %s", pm.Root())
		}
	}()
	// 配置文件里手改插件段同样算数：只有插件段变了才重建，避免每次改端口都全量探测。
	st.OnChange(func(c *store.Config, cause error) {
		if cause != nil || c == nil {
			return
		}
		go pm.SyncConfig(ctx)
	})

	app := server.New(st, rt, jr, version)
	app.SetBuild(commit, buildTime) // 导出配置时把构建信息一起写进文件
	app.SetPlugins(pm)

	// 两个监听各管一摊：面板常驻，对外服务可停。
	svc := netlisten.New(app.Handler())
	admin := netlisten.New(app.AdminHandler())
	app.SetListen(svc) // 面板改地址、状态页显示实际地址都走这里
	app.SetAdminListen(admin)

	adminAddr := strings.TrimSpace(cfg.AdminListen)
	if adminAddr == "" {
		adminAddr = store.DefaultAdminListen
	}
	// 两个端口撞车时把面板顺延一位，保证停止对外服务后面板仍有入口。
	if netlisten.SameAddr(adminAddr, addr) {
		shifted := netlisten.ShiftPort(adminAddr, 1)
		log.Printf("[listen] 面板地址与对外地址相同（%s），面板改用 %s", adminAddr, shifted)
		adminAddr = shifted
	}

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
		// 看护进程要等的是当前实际监听的端口，不是配置里那个（可能已被页面改过）。
		// 面板一定在，用它；对外服务可能已被关掉。
		if err := relaunch.Spawn(admin.Addr(), restartDelay, os.Args[1:]); err != nil {
			log.Printf("[restart] 看护进程启动失败，放弃重启: %v", err)
			return
		}
		os.Exit(0)
	})

	if err := svc.Start(addr); err != nil {
		log.Fatalf("监听 %s 失败: %v", addr, err)
	}
	if err := admin.Start(adminAddr); err != nil {
		_ = svc.Stop()
		log.Fatalf("面板监听 %s 失败: %v（可在配置里改 admin_listen）", adminAddr, err)
	}

	// 手改配置文件里的 listen / admin_listen 同样算数：变了就在运行中切过去，
	// 切不动（端口被占）只记一行日志，进程继续在原地址服务。
	st.OnChange(func(c *store.Config, cause error) {
		if cause != nil || c == nil {
			return
		}
		if v := strings.TrimSpace(c.Listen); v != "" && v != svc.Addr() {
			if err := svc.Swap(v); err != nil {
				log.Printf("[listen] 配置里的 %s 未能生效: %v", v, err)
			}
		}
		if v := strings.TrimSpace(c.AdminListen); v != "" && v != admin.Addr() {
			if err := admin.Swap(v); err != nil {
				log.Printf("[listen] 配置里的 admin_listen %s 未能生效: %v", v, err)
			}
		}
	})

	go func() {
		<-ctx.Done()
		_ = svc.Stop()
		_ = admin.Stop()
	}()

	log.Printf("UnionStudioNode %s 启动，面板 %s，对外服务 %s，配置 %s，日志 %v",
		version, admin.Addr(), svc.Addr(), *configPath, cfg.Log.Enabled)
	if !isLoopbackAddr(admin.Addr()) {
		log.Printf("注意：面板监听在 %s 不是本机回环地址，而管理接口（改配置、重启、上游密钥）没有鉴权，"+
			"只应在可信网络里这样部署", admin.Addr())
	}

	<-ctx.Done()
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
