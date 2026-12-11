package server

import (
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"unionstudio/internal/store"
)

// switchHandler 是挂在监听器上的唯一入口。监听器一旦起来就不再重建，
// 换目标只是改它内部的指向，于是「完整服务」与「暂停控制页」可以共用同一个端口。
type switchHandler struct {
	mu sync.RWMutex
	h  http.Handler
}

func (sw *switchHandler) Set(h http.Handler) {
	sw.mu.Lock()
	sw.h = h
	sw.mu.Unlock()
}

func (sw *switchHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	sw.mu.RLock()
	h := sw.h
	sw.mu.RUnlock()
	if h == nil {
		http.Error(w, "服务尚未就绪", http.StatusServiceUnavailable)
		return
	}
	h.ServeHTTP(w, r)
}

// pausedListening 表示当前是否只在回环地址上保留控制页。
func (s *Server) pausedListening() bool { return s.pausedFlag.Load() }

// PauseListening 停止对外监听，只在 127.0.0.1 的同一端口上起一个控制页。
// 配置文件不改：进程重启后按配置恢复监听。返回值是控制页地址。
func (s *Server) PauseListening() (string, error) {
	if s.ls == nil || s.sw == nil {
		return "", errors.New("当前进程未启用监听控制")
	}
	if s.pausedListening() {
		return s.ls.Addr(), nil
	}

	prev := s.currentAddr()
	if prev == "" {
		prev = s.st.Snapshot().Listen
	}
	port := portOf(prev)
	if port == "" {
		return "", fmt.Errorf("当前监听地址无法解析：%q", prev)
	}
	ctrl := net.JoinHostPort("127.0.0.1", port)

	// 先换目标再关旧监听：旧连接排空期间打进来的请求已经落到控制页上。
	s.sw.Set(http.HandlerFunc(s.servePaused))
	if err := s.ls.Stop(); err != nil {
		log.Printf("[listen] 关闭旧监听时仍有连接未结束: %v", err)
	}
	if err := s.ls.Start(ctrl); err != nil {
		// 控制页起不来就等于彻底失联，退回原样最稳。
		s.sw.Set(s.full)
		if e2 := s.ls.Start(prev); e2 != nil {
			return "", fmt.Errorf("暂停失败（%v），恢复原监听也失败（%v）", err, e2)
		}
		return "", fmt.Errorf("暂停失败：%v", err)
	}
	s.pausedFlag.Store(true)
	return ctrl, nil
}

// ResumeListening 按配置文件里的地址恢复对外监听。
// 起不来时退回控制页，让调用方还有机会再试一次。
func (s *Server) ResumeListening() (string, error) {
	if s.ls == nil || s.sw == nil {
		return "", errors.New("当前进程未启用监听控制")
	}
	cfg := s.st.Snapshot().Listen
	if strings.TrimSpace(cfg) == "" {
		cfg = store.DefaultListen
	}

	s.sw.Set(s.full)
	if s.ls.Listening() {
		if err := s.ls.Stop(); err != nil {
			log.Printf("[listen] 关闭控制页时仍有连接未结束: %v", err)
		}
	}
	if err := s.ls.Start(cfg); err != nil {
		s.sw.Set(http.HandlerFunc(s.servePaused))
		if port := portOf(cfg); port != "" {
			if e2 := s.ls.Start(net.JoinHostPort("127.0.0.1", port)); e2 != nil {
				return "", fmt.Errorf("恢复监听 %s 失败：%v；退回控制页也失败：%v", cfg, err, e2)
			}
		}
		return "", fmt.Errorf("恢复监听 %s 失败：%v", cfg, err)
	}
	s.pausedFlag.Store(false)
	return s.ls.Addr(), nil
}

// servePaused 只在「已停止对外监听」时对外提供，作用范围仅限回环地址：
// 一个说明页，加上重新开启监听的入口。
func (s *Server) servePaused(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/listen":
		// 先回包再恢复：恢复要关掉这条连接，如果同步做就得等自己结束。
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, `{"ok":true,"resuming":true}`)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		go func() {
			time.Sleep(150 * time.Millisecond)
			addr, err := s.ResumeListening()
			if err != nil {
				log.Printf("[listen] 恢复失败: %v", err)
				return
			}
			log.Printf("[listen] 已恢复监听 %s", addr)
		}()
	case r.Method == http.MethodGet && r.URL.Path == "/api/status":
		writeJSON(w, http.StatusOK, map[string]any{
			"listening": false,
			"paused":    true,
			"listen":    "",
			"version":   s.version,
		})
	case r.Method == http.MethodGet && (r.URL.Path == "/" || r.URL.Path == "/index.html"):
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, pausedPage(s.version, s.st.Snapshot().Listen))
	case r.Method == http.MethodHead:
		w.WriteHeader(http.StatusNoContent)
	default:
		writeErr(w, http.StatusServiceUnavailable, "listen_paused",
			"对外服务已停止监听，请在本机控制页重新开启")
	}
}

// portOf 取出地址里的端口；解析不出来时返回空串。
func portOf(addr string) string {
	_, p, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	return p
}

// pausedPage 是停止监听后唯一可访问的页面。故意只依赖内联样式：
// 此时静态资源不一定还能取到，页面必须自己站得住。
func pausedPage(version, cfgAddr string) string {
	v := html.EscapeString(version)
	cfg := html.EscapeString(cfgAddr)
	return `<!doctype html>
<html lang="zh"><head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>已停止监听 · UnionStudio</title>
<style>
:root{color-scheme:light dark}
*{box-sizing:border-box}
body{margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;
background:#f5f6f8;color:#1c1f24;
font:15px/1.65 -apple-system,"Segoe UI","Microsoft YaHei",system-ui,sans-serif}
main{width:min(560px,92vw);background:#fff;border:1px solid #e3e6ea;border-radius:14px;
padding:34px 34px 28px;box-shadow:0 10px 30px rgba(20,26,36,.06)}
.badge{display:inline-flex;align-items:center;gap:8px;font-size:12.5px;font-weight:600;
color:#8a5a00;background:#fff6e2;border:1px solid #f2dfb4;border-radius:999px;padding:4px 11px}
.badge i{width:7px;height:7px;border-radius:50%;background:#d99a00;display:inline-block}
h1{font-size:21px;margin:16px 0 8px;letter-spacing:.2px}
p{margin:0 0 12px;color:#4b535e}
dl{display:grid;grid-template-columns:auto 1fr;gap:6px 16px;margin:18px 0 20px;
padding:14px 16px;background:#f7f8fa;border-radius:10px;font-size:13.5px}
dt{color:#7b8593}
dd{margin:0;font-family:ui-monospace,Consolas,monospace;word-break:break-all}
button{font:inherit;font-weight:600;color:#fff;background:#1f6feb;border:0;border-radius:9px;
padding:10px 20px;cursor:pointer}
button:hover{background:#1a5fd0}
button:disabled{background:#9db7e8;cursor:default}
.tip{font-size:12.5px;color:#8b929c;margin:14px 0 0}
#msg{font-size:13px;margin-top:12px;min-height:20px}
#msg.ok{color:#1a7f37}
#msg.bad{color:#c0392b}
footer{margin-top:22px;padding-top:14px;border-top:1px solid #eef0f3;font-size:12px;color:#9aa1ab}
</style></head>
<body>
<main>
<div class="badge"><i></i>已停止对外监听</div>
<h1>UnionStudio 仍在运行，只是不再对外提供服务</h1>
<p>上游配置、聚合模型、最近请求记录都还在，进程没有退出。重新开启监听后，原来的地址与端口照旧可用。</p>
<dl>
<dt>恢复后监听</dt><dd id="tgt">` + cfg + `</dd>
<dt>版本</dt><dd>` + v + `</dd>
</dl>
<button id="btn" onclick="resume()">开启监听</button>
<div id="msg"></div>
<p class="tip">这个开关只管监听，不退出进程。彻底退出请关闭控制台窗口或在任务管理器里结束进程。</p>
<footer>停止监听期间只有本机能打开这个页面，局域网内其它设备访问不到。</footer>
</main>
<script>
// 恢复后回到同一台机器的配置端口：原地址可能是 0.0.0.0 之类的绑定形式，
// 直接照抄会打不开，所以只取端口、主机沿用当前访问用的主机名。
function targetURL(){
  var raw = document.getElementById('tgt').textContent || '';
  var m = raw.match(/([0-9]+)\s*$/);
  return location.protocol + '//' + location.hostname + ':' + (m ? m[1] : location.port);
}
async function resume(){
  const btn = document.getElementById('btn'), msg = document.getElementById('msg');
  btn.disabled = true; msg.className = ''; msg.textContent = '正在开启…';
  try{
    await fetch('/api/listen', {method:'POST', headers:{'Content-Type':'application/json'}, body: JSON.stringify({on: true})});
    const url = targetURL();
    msg.className = 'ok';
    msg.textContent = '已开启，正在切到 ' + url + ' …页面若没自动跳转，请手动打开这个地址。';
    setTimeout(function(){ location.href = url; }, 1200);
  }catch(e){
    btn.disabled = false; msg.className = 'bad'; msg.textContent = '开启失败，请重试；若持续失败，查看控制台日志。';
  }
}
</script>
</body></html>`
}
