// Package server 提供对外 OpenAI 兼容端点、管理接口与状态页。
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"unionstudionode/internal/journal"
	"unionstudionode/internal/listen"
	"unionstudionode/internal/plugin"
	"unionstudionode/internal/router"
	"unionstudionode/internal/store"
	"unionstudionode/internal/web"

	"unionstudio/platform/logx"
	"unionstudio/platform/notify"
	pweb "unionstudio/platform/web"
)

// Server 承载 HTTP 路由。
type Server struct {
	st      *store.Store
	rt      *router.Router
	jr      *journal.Journal
	pm      *plugin.Manager
	version string
	commit  string
	builtAt string
	client  *http.Client
	ls      *listen.Server // 对外服务监听，可停
	als     *listen.Server // 管理面板监听，常驻
	restart func()
	stop    func()

	// 平台运行日志与通知中心：由 main 装配后注入，nil 时对应接口回 501。
	logs  *logx.Manager
	notes *notify.Manager

	restarting atomic.Bool // 防止重复触发重启

	full  http.Handler // 对外端口的路由
	admin http.Handler // 管理端口的路由
	ui    *web.UI      // 面板：US 平台骨架 + USN 的三个页面片段
}

// SetBuild 注入提交号与构建时间，导出配置时写进文件头。
func (s *Server) SetBuild(commit, builtAt string) {
	s.commit = commit
	s.builtAt = builtAt
}

// SetRestart 注入自重启动作；不注入时重启接口返回 501。
func (s *Server) SetRestart(fn func()) { s.restart = fn }

// SetStop 注入停止动作；不注入时停止接口返回 501。
func (s *Server) SetStop(fn func()) { s.stop = fn }

// SetListen 注入对外服务的监听管理器：状态页报的是它当前实际绑定的地址，
// 面板改地址时也直接在它上面切，不需要重启进程。
func (s *Server) SetListen(ls *listen.Server) { s.ls = ls }

// SetAdminListen 注入管理面板的监听管理器。它常驻，面板的开关碰不到它。
func (s *Server) SetAdminListen(ls *listen.Server) { s.als = ls }

// SetLogs 注入平台运行日志管理器；/api/logs 与状态页日志摘要都从它读。
func (s *Server) SetLogs(m *logx.Manager) { s.logs = m }

// SetNotifications 注入通知中心管理器；顶栏铃铛与 /api/notifications* 由它提供。
func (s *Server) SetNotifications(m *notify.Manager) { s.notes = m }

// SetPlugins 注入插件管理器；不注入时插件接口一律 501。
func (s *Server) SetPlugins(pm *plugin.Manager) { s.pm = pm }

// currentAddr 返回此刻真正在监听的地址；未监听时为空。
func (s *Server) currentAddr() string {
	if s.ls == nil {
		return ""
	}
	return s.ls.Addr()
}

// New 构造 Server。面板由 internal/web 挂在 US 平台骨架上渲染。
func New(st *store.Store, rt *router.Router, jr *journal.Journal, version string) *Server {
	s := &Server{
		st:      st,
		rt:      rt,
		jr:      jr,
		version: version,
		client: &http.Client{
			// 不设整体超时：流式响应可能持续数分钟，超时由上游与客户端控制。
			Transport: &http.Transport{
				MaxIdleConns:        64,
				MaxIdleConnsPerHost: 16,
				DisableCompression:  true,
				// 上游连上了却一直不回响应头时，别让这个请求永久占着并发。
				// 模型首包一般几十秒，5 分钟对正常请求足够宽松。
				ResponseHeaderTimeout: 5 * time.Minute,
			},
		},
	}
	// 模板与文案都在 embed 里，解析失败只可能是构建问题；
	// 这里不退化成“能跑但没页面”，而是把错误留给启动阶段报出来。
	ui, err := web.New(version)
	if err != nil {
		log.Printf("面板初始化失败: %v", err)
	} else {
		s.ui = ui
		// 设置页只把 schema 交给平台模板；概览与插件页不带额外数据。
		ui.SetPageData(func(pageID string) any {
			if pageID == pweb.PageSettings {
				return s.settingsPage()
			}
			return nil
		})
	}
	return s
}

// Handler 返回对外服务的路由表：面板加 /v1，两个端口里只有它转发推理请求。
func (s *Server) Handler() http.Handler {
	if s.full == nil {
		s.full = s.routes(true)
	}
	return s.full
}

// AdminHandler 返回管理面板的路由表：只有页面与 /api。
// /v1 在这里明确回 404 —— 面板端口不转发推理，否则「停止对外服务」就成了换个端口继续用。
func (s *Server) AdminHandler() http.Handler {
	if s.admin == nil {
		s.admin = s.routes(false)
	}
	return s.admin
}

func (s *Server) routes(withV1 bool) http.Handler {
	mux := http.NewServeMux()

	if withV1 {
		mux.HandleFunc("GET /v1/models", s.handleModels)
		mux.HandleFunc("GET /v1/models/{id}", s.handleModelDetail)
		mux.HandleFunc("POST /v1/{path...}", s.handleProxy)
		mux.HandleFunc("GET /v1/{path...}", s.handleProxy)
	} else {
		// 显式带方法，否则和下面 "GET /" 的模式冲突。
		mux.HandleFunc("GET /v1/", s.handleV1OnAdmin)
		mux.HandleFunc("POST /v1/", s.handleV1OnAdmin)
	}

	mux.HandleFunc("GET /api/status", s.handleStatus)
	mux.HandleFunc("GET /api/fs", s.handleFS)
	mux.HandleFunc("POST /api/fs/upload", s.handleFSUpload)
	mux.HandleFunc("GET /api/events", s.handleEvents)
	mux.HandleFunc("GET /api/config", s.handleGetConfig)
	mux.HandleFunc("POST /api/config", s.handlePostConfig)
	mux.HandleFunc("GET /api/config/export", s.handleExportConfig)
	mux.HandleFunc("POST /api/config/import", s.handleImportConfig)
	mux.HandleFunc("GET /api/upstreams", s.handleListUpstreams)
	mux.HandleFunc("POST /api/upstreams", s.handlePutUpstream)
	mux.HandleFunc("DELETE /api/upstreams/{id}", s.handleDeleteUpstream)
	mux.HandleFunc("POST /api/upstreams/{id}/probe", s.handleProbe)
	mux.HandleFunc("POST /api/probe-models", s.handleProbeModels)
	mux.HandleFunc("POST /api/listen", s.handleListen)
	mux.HandleFunc("POST /api/listen/reset", s.handleListenReset)
	mux.HandleFunc("POST /api/restart", s.handleRestart)
	mux.HandleFunc("POST /api/stop", s.handleStop)

	// 平台统一提供：设置保存端点、运行日志查看与通知中心。
	pweb.MountSettings(mux, s.settingsPage())
	logx.Mount(mux, s.logs)
	notify.Mount(mux, s.notes)

	// 插件：列表、扫描、安装、启停、参数与自定义动作。
	mux.HandleFunc("GET /api/plugins", s.handlePlugins)
	mux.HandleFunc("POST /api/plugins/rescan", s.handlePluginsRescan)
	mux.HandleFunc("POST /api/plugins/install", s.handlePluginInstall)
	mux.HandleFunc("POST /api/plugins/{id}/toggle", s.handlePluginToggle)
	mux.HandleFunc("POST /api/plugins/{id}/config", s.handlePluginConfig)
	mux.HandleFunc("POST /api/plugins/{id}/op", s.handlePluginOp)
	mux.HandleFunc("DELETE /api/plugins/{id}", s.handlePluginDelete)

	// 页面与静态资源都交给面板处理器：路由表与 US 一致（/、/p/<id>、/assets/<name>）。
	if s.ui != nil {
		mux.Handle("GET /", s.ui.Handler())
	} else {
		mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "面板未就绪", http.StatusInternalServerError)
		})
	}
	return mux
}

// ---------- 聚合模型 ----------

type modelObj struct {
	ID               string   `json:"id"`
	Object           string   `json:"object"`
	Created          int64    `json:"created"`
	OwnedBy          string   `json:"owned_by"`
	UnionConcurrency int      `json:"x_union_concurrency"`
	UnionUpstreams   []string `json:"x_union_upstreams"`
	UnionInflight    int      `json:"x_union_inflight"`
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	mvs := s.rt.Models()
	now := time.Now().Unix()
	data := make([]modelObj, 0, len(mvs))
	for _, mv := range mvs {
		ids := make([]string, 0, len(mv.Routes))
		for _, rt := range mv.Routes {
			ids = append(ids, rt.UpstreamID)
		}
		data = append(data, modelObj{
			ID:               mv.ID,
			Object:           "model",
			Created:          now,
			OwnedBy:          "unionstudionode",
			UnionConcurrency: mv.Concurrency,
			UnionUpstreams:   ids,
			UnionInflight:    mv.Inflight,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func (s *Server) handleModelDetail(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	for _, mv := range s.rt.Models() {
		if mv.ID == id {
			ids := make([]string, 0, len(mv.Routes))
			for _, rt := range mv.Routes {
				ids = append(ids, rt.UpstreamID)
			}
			// 与 /v1/models 列表保持同一组扁平字段，客户端不用为详情单独适配
			writeJSON(w, http.StatusOK, map[string]any{
				"id":                  mv.ID,
				"object":              "model",
				"owned_by":            "unionstudionode",
				"x_union_concurrency": mv.Concurrency,
				"x_union_upstreams":   ids,
				"x_union_inflight":    mv.Inflight,
				"x_union":             mv,
			})
			return
		}
	}
	writeErr(w, http.StatusNotFound, "model_not_found", "没有上游提供该模型: "+id)
}

// ---------- 请求透传 ----------

const maxBody = 128 << 20 // 128 MiB，足够容纳超长上下文请求

func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	// 多读 1 字节用来判断是否超限：直接 LimitReader 会把超长请求体截断，
	// 表现为「缺少 model 字段」这种驴唇不对马嘴的报错。
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "body_read_failed", err.Error())
		return
	}
	if len(body) > maxBody {
		msg := fmt.Sprintf("请求体超过 %d MiB 上限", maxBody>>20)
		writeErr(w, http.StatusRequestEntityTooLarge, "body_too_large", msg)
		return
	}

	model := extractModel(body)
	if model == "" {
		writeErr(w, http.StatusBadRequest, "missing_model", "请求体缺少 model 字段")
		return
	}

	// 一进来就登记为「进行中」，这样长耗时的流式请求在结束前也能在面板上看到。
	flight := s.rt.Begin(model, r.URL.Path)
	defer s.rt.End(flight)

	// 日志关闭时这里是空串，不做任何拷贝。
	logReq, logReqCut := s.bodyForLog(body)

	cfg := s.st.Snapshot()
	queue := time.Duration(cfg.QueueTimeoutSec) * time.Second
	if queue <= 0 {
		queue = 30 * time.Second
	}
	qStart := time.Now()
	qctx, cancel := context.WithTimeout(r.Context(), queue)
	up, release, err := s.rt.Acquire(qctx, model)
	cancel()
	queueMS := time.Since(qStart).Milliseconds()
	if err != nil {
		code, kind, msg := http.StatusServiceUnavailable, "no_upstream", err.Error()
		if err == router.ErrBusy {
			code, kind = http.StatusTooManyRequests, "concurrency_exhausted"
			msg = fmt.Sprintf("模型 %s 的所有并发在 %s 内未空出", model, queue)
		}
		s.record(start, router.Recent{
			At: start, Model: model, Path: r.URL.Path, Status: code, QueueMS: queueMS,
			DurationMS: time.Since(start).Milliseconds(), Error: msg,
		}, journal.Entry{
			At: start, Model: model, Method: r.Method, Path: r.URL.Path, Status: code,
			QueueMS: queueMS, DurationMS: time.Since(start).Milliseconds(),
			Client: r.RemoteAddr, Error: msg,
			ReqBody: logReq, ReqTruncated: logReqCut,
		})
		writeErr(w, code, kind, msg)
		return
	}
	defer release()
	s.rt.SetUpstream(flight, up.ID)

	target := joinTarget(up.BaseURL, r.URL.Path)
	if target == "" {
		msg := "无法映射到上游路径: " + r.URL.Path
		s.record(start, router.Recent{
			At: start, Model: model, UpstreamID: up.ID, Path: r.URL.Path,
			Status: http.StatusBadRequest, QueueMS: queueMS,
			DurationMS: time.Since(start).Milliseconds(), Error: msg,
		}, journal.Entry{
			At: start, Model: model, Upstream: up.ID, Method: r.Method, Path: r.URL.Path,
			Status: http.StatusBadRequest, QueueMS: queueMS,
			DurationMS: time.Since(start).Milliseconds(), Client: r.RemoteAddr,
			Error: msg, ReqBody: logReq, ReqTruncated: logReqCut,
		})
		writeErr(w, http.StatusBadRequest, "bad_path", msg)
		return
	}
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	// 单条请求的总超时（含排队后的上游传输）。0 表示不限，长流式响应靠它兜底。
	upCtx := r.Context()
	if up.TimeoutSec > 0 {
		var cancelTimeout context.CancelFunc
		upCtx, cancelTimeout = context.WithTimeout(upCtx, time.Duration(up.TimeoutSec)*time.Second)
		defer cancelTimeout()
	}
	req, err := http.NewRequestWithContext(upCtx, r.Method, target, bytes.NewReader(body))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "build_request_failed", err.Error())
		return
	}
	copyHeaders(req.Header, r.Header)
	req.Header.Del("Authorization")
	req.Header.Del("Host")
	if up.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+up.APIKey)
	}
	req.ContentLength = int64(len(body))

	resp, err := s.client.Do(req)
	if err != nil {
		s.record(start, router.Recent{
			At: start, Model: model, UpstreamID: up.ID, Path: r.URL.Path,
			Status: http.StatusBadGateway, QueueMS: queueMS,
			DurationMS: time.Since(start).Milliseconds(), Error: err.Error(),
		}, journal.Entry{
			At: start, Model: model, Upstream: up.ID, Method: r.Method, Path: r.URL.Path,
			Status: http.StatusBadGateway, QueueMS: queueMS,
			DurationMS: time.Since(start).Milliseconds(), Client: r.RemoteAddr,
			Error: err.Error(), ReqBody: logReq, ReqTruncated: logReqCut,
		})
		writeErr(w, http.StatusBadGateway, "upstream_error", fmt.Sprintf("%s: %v", up.ID, err))
		return
	}
	defer resp.Body.Close()

	copyHeaders(w.Header(), resp.Header)
	// 透传时 Transport 关掉了自动解压（DisableCompression），正文就是上游原样的
	// 压缩字节，因此 Content-Encoding 必须跟着保留，否则客户端拿到压缩数据却没有
	// 解压标记，直接变成乱码。只删 Content-Length，长度由分块传输重新计算。
	w.Header().Del("Content-Length")
	w.WriteHeader(resp.StatusCode)
	s.rt.SetStream(flight, strings.Contains(resp.Header.Get("Content-Type"), "event-stream"))

	logOn := s.jr.Enabled()
	cap := &tailCap{max: s.jr.MaxBody()}

	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32<<10)
	var written int64
	var ttft int64 = -1
	clientAbort := false
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				clientAbort = true
				break
			}
			if ttft < 0 {
				ttft = time.Since(start).Milliseconds()
			}
			written += int64(n)
			s.rt.AddBytes(flight, int64(n))
			if logOn {
				cap.Write(buf[:n])
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr != nil {
			break
		}
	}

	isStream := strings.Contains(resp.Header.Get("Content-Type"), "event-stream")
	entry := journal.Entry{
		At: start, Model: model, Upstream: up.ID, Method: r.Method, Path: r.URL.Path,
		Status: resp.StatusCode, QueueMS: queueMS, TTFTms: ttft,
		DurationMS: time.Since(start).Milliseconds(), Bytes: written, Stream: isStream,
		Client: r.RemoteAddr, ReqBody: logReq, ReqTruncated: logReqCut,
		ClientAbort: clientAbort, RespTruncated: cap.dropped > 0,
	}
	if logOn {
		entry.RespBody = string(cap.data)
	}
	s.rt.Record(router.Recent{
		At: start, Model: model, UpstreamID: up.ID, Path: r.URL.Path,
		Status: resp.StatusCode, QueueMS: queueMS, TTFTms: ttft, DurationMS: entry.DurationMS,
		Bytes: written, Stream: isStream,
	})
	s.jr.Record(entry)
}

// record 同时写入内存环形与日志文件。
func (s *Server) record(start time.Time, rec router.Recent, entry journal.Entry) {
	s.rt.Record(rec)
	s.jr.Record(entry)
}

// bodyForLog 在日志关闭时不做任何拷贝，避免无谓分配。
// 请求正文保留头部窗口：system prompt 与早期消息在头部，重复的对话在尾部。
func (s *Server) bodyForLog(body []byte) (string, bool) {
	if !s.jr.Enabled() {
		return "", false
	}
	max := s.jr.MaxBody()
	if max > 0 && len(body) > max {
		return string(body[:max]), true
	}
	return string(body), false
}

// tailCap 累积响应正文，只保留最后 max 字节。
// 超时、截断、上游断流这类问题的有效信息在响应尾部，留头部等于留了个开头。
// max <= 0 表示不截断，此时按原样累积（调用方自己承担内存）。
type tailCap struct {
	max     int
	data    []byte
	dropped int
}

// Write 追加一段正文，超过上限时丢掉最早的部分。
func (t *tailCap) Write(p []byte) {
	if len(p) == 0 {
		return
	}
	if t.max <= 0 {
		t.data = append(t.data, p...)
		return
	}
	if len(p) >= t.max {
		t.dropped += len(t.data) + len(p) - t.max
		t.data = append(t.data[:0], p[len(p)-t.max:]...)
		return
	}
	if over := len(t.data) + len(p) - t.max; over > 0 {
		t.dropped += over
		t.data = append(t.data[:0], t.data[over:]...)
	}
	t.data = append(t.data, p...)
}

// joinTarget 把对外路径拼到上游 base_url 上。
// 上游 base_url 一般已经带版本段（如 http://host:8000/v1），
// 而对外的路径同样以 /v1 开头，直接相加会得到 /v1/v1/responses，
// 因此先把重复的版本段剥掉再拼。
func joinTarget(base, path string) string {
	base = strings.TrimRight(base, "/")
	if base == "" {
		return ""
	}
	if strings.HasSuffix(base, "/v1") {
		if path == "/v1" || path == "/v1/" {
			return base
		}
		if strings.HasPrefix(path, "/v1/") {
			path = path[len("/v1"):]
		}
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return base + path
}

// extractModel 从请求体里取出 model 字段，不做完整反序列化以节省长请求的开销。
func extractModel(body []byte) string {
	var probe struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		return ""
	}
	return strings.TrimSpace(probe.Model)
}

// ---------- 管理接口 ----------

// statusView 是 /api/status 的完整载荷。
type statusView struct {
	router.Status
	Log            journal.Stats  `json:"log"`
	ConfigPath     string         `json:"config_path"`
	ConfigError    string         `json:"config_error"`
	ConfigErrorAt  time.Time      `json:"config_error_at"`
	Listening      bool           `json:"listening"`
	AdminListen    string         `json:"admin_listen"`
	AdminListening bool           `json:"admin_listening"`
	Notifications  notify.Summary `json:"notifications"`
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.statusView())
}

// statusView 组装一次完整状态快照。
func (s *Server) statusView() statusView {
	msg, at := s.st.LastError()
	st := s.rt.Snapshot(s.version)
	// listen 只报对外服务：停掉之后这里就是空串，面板仍走 admin_listen。
	if a := s.currentAddr(); a != "" {
		st.Listen = a
	} else {
		st.Listen = ""
	}
	view := statusView{
		Status:         st,
		Log:            s.jr.Stats(),
		ConfigPath:     s.st.Path(),
		ConfigError:    msg,
		ConfigErrorAt:  at,
		Listening:      s.currentAddr() != "",
		AdminListen:    s.adminAddr(),
		AdminListening: s.adminAddr() != "",
	}
	if s.notes != nil {
		view.Notifications = s.notes.Summary()
	}
	return view
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	send := func() bool {
		raw, err := json.Marshal(s.statusView())
		if err != nil {
			return true
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", raw); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	// 先推一帧再等 ticker，否则客户端要空等一个周期才看到数据。
	if !send() {
		return
	}

	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
			if !send() {
				return
			}
		}
	}
}

func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	msg, at := s.st.LastError()
	cfg := s.st.Snapshot()
	// 日志目录在配置里允许写相对路径，界面只显示解析后的绝对路径，避免"logs 到底落在哪"的歧义。
	logDir := cfg.Log.Dir
	if logDir != "" && !filepath.IsAbs(logDir) {
		logDir = filepath.Join(filepath.Dir(s.st.Path()), logDir)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"config":          cfg,
		"path":            s.st.Path(),
		"log_dir_abs":     filepath.Clean(logDir),
		"config_error":    msg,
		"config_error_at": at,
	})
}

// handleRestart 先把应答返回给页面，再触发自重启。
// 重启不等在飞请求：直接退出进程，由看护进程延迟拉起。
func (s *Server) handleRestart(w http.ResponseWriter, r *http.Request) {
	if s.restart == nil {
		writeErr(w, http.StatusNotImplemented, "restart_unsupported", "当前进程未启用自重启")
		return
	}
	// 连点两下会起两个看护进程，后一个必然抢不到端口，干脆只认第一次。
	if !s.restarting.CompareAndSwap(false, true) {
		writeErr(w, http.StatusConflict, "already_restarting", "重启已经在进行中")
		return
	}
	inflight := len(s.rt.Inflight())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "inflight": inflight, "delay_sec": 5})
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	go func() {
		// 给应答一点时间落到浏览器，随后交由回调退出进程。
		time.Sleep(300 * time.Millisecond)
		s.restart()
	}()
}

// handleStop 让服务自己退出。先回响应再停，否则浏览器只看到连接被重置。
func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	if s.stop == nil {
		writeErr(w, http.StatusNotImplemented, "stop_unsupported", "当前进程未启用停止控制")
		return
	}
	inflight := len(s.rt.Inflight())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "inflight": inflight})
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		s.stop()
	}()
}

// handleListen 单独控制监听：换地址、换端口、停止与恢复，进程都不退出。
// 换地址的顺序是先在新地址上起监听，成了才写配置；绑不上则旧监听与配置都保持原样。
func (s *Server) handleListen(w http.ResponseWriter, r *http.Request) {
	var p struct {
		Listen string `json:"listen"`
		On     *bool  `json:"on"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&p); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	if s.ls == nil {
		writeErr(w, http.StatusNotImplemented, "listen_unsupported", "当前进程未启用监听控制")
		return
	}

	// 开关：on=false 停掉对外服务，面板（admin_listen）不受影响；
	// on=true 按配置里的 listen 重新打开。
	if p.On != nil {
		if *p.On {
			now, err := s.ResumeService()
			if err != nil {
				writeErr(w, http.StatusConflict, "listen_failed", err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "listen": now, "listening": true})
			return
		}
		// 先回包再关：关掉的那条连接可能正是发起这次请求的连接。
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "listening": false, "admin_listen": s.adminAddr()})
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		go func() {
			time.Sleep(150 * time.Millisecond)
			if err := s.PauseService(); err != nil {
				log.Printf("[listen] 关闭对外服务失败: %v", err)
				return
			}
			log.Printf("[listen] 对外服务已停止，面板仍在 %s", s.adminAddr())
		}()
		return
	}

	addr := strings.TrimSpace(p.Listen)
	if addr == "" {
		writeErr(w, http.StatusBadRequest, "invalid_listen", "listen 不能为空，形如 127.0.0.1:8080")
		return
	}
	if sameBind(addr, s.adminAddr()) {
		writeErr(w, http.StatusBadRequest, "invalid_listen",
			"对外服务不能与面板使用同一地址（"+s.adminAddr()+"），面板需要独立端口")
		return
	}

	prev := s.ls.Addr()
	if prev == "" {
		// 对外服务已经停掉时改地址：只写配置，开关仍在关的状态。
		cur := s.st.Snapshot()
		cur.Listen = addr
		if err := s.st.Replace(cur); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid_config", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "listen": "", "saved": addr, "listening": false})
		return
	}
	if err := s.ls.Swap(addr); err != nil {
		writeErr(w, http.StatusConflict, "listen_failed", "无法监听 "+addr+"："+err.Error())
		return
	}
	now := s.ls.Addr()

	cur := s.st.Snapshot()
	cur.Listen = now
	if err := s.st.Replace(cur); err != nil {
		// 写不进配置就把监听切回去，别让「运行态」和「配置文件」对不上。
		if prev != "" {
			_ = s.ls.Swap(prev)
		}
		writeErr(w, http.StatusBadRequest, "invalid_config", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "listen": now, "previous": prev})
}

func (s *Server) handlePostConfig(w http.ResponseWriter, r *http.Request) {
	// 全部用指针：只改请求里带了的字段。早先 Log/Recent 用值类型接收，
	// 漏传 enabled / keep_days 会被当成 false / 0，等于把日志关掉、把清理关掉。
	var p struct {
		Listen           *string `json:"listen"`
		AdminListen      *string `json:"admin_listen"`
		QueueTimeoutSec  *int    `json:"queue_timeout_sec"`
		ProbeIntervalSec *int    `json:"probe_interval_sec"`
		Log              *struct {
			Enabled      *bool   `json:"enabled"`
			Dir          *string `json:"dir"`
			MaxBodyBytes *int    `json:"max_body_bytes"`
			KeepDays     *int    `json:"keep_days"`
		} `json:"log"`
		Recent *struct {
			Enabled *bool `json:"enabled"`
			Limit   *int  `json:"limit"`
		} `json:"recent"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&p); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}

	cur := s.st.Snapshot()
	// 显式传了空值 / 0 时直接拒掉：Replace 会先套默认值，否则「清空 listen」
	// 会被悄悄改成 127.0.0.1:8080，重启后端口让人一头雾水。
	if p.Listen != nil {
		if strings.TrimSpace(*p.Listen) == "" {
			writeErr(w, http.StatusBadRequest, "invalid_config", "listen 不能为空")
			return
		}
		cur.Listen = *p.Listen
	}
	if p.AdminListen != nil {
		if strings.TrimSpace(*p.AdminListen) == "" {
			writeErr(w, http.StatusBadRequest, "invalid_config", "admin_listen 不能为空")
			return
		}
		cur.AdminListen = *p.AdminListen
	}
	// 两个监听不能是同一个地址：面板要在对外服务停掉之后还能打开。
	if sameBind(cur.Listen, cur.AdminListen) {
		writeErr(w, http.StatusBadRequest, "invalid_config",
			"对外服务与面板不能使用同一个地址（"+cur.Listen+"），面板需要独立端口")
		return
	}
	if p.QueueTimeoutSec != nil {
		if *p.QueueTimeoutSec < 1 {
			writeErr(w, http.StatusBadRequest, "invalid_config", "queue_timeout_sec 不能小于 1")
			return
		}
		cur.QueueTimeoutSec = *p.QueueTimeoutSec
	}
	if p.ProbeIntervalSec != nil {
		if *p.ProbeIntervalSec < 1 {
			writeErr(w, http.StatusBadRequest, "invalid_config", "probe_interval_sec 不能小于 1")
			return
		}
		cur.ProbeIntervalSec = *p.ProbeIntervalSec
	}
	if p.Log != nil {
		if p.Log.Enabled != nil {
			cur.Log.Enabled = *p.Log.Enabled
		}
		if p.Log.Dir != nil {
			cur.Log.Dir = *p.Log.Dir
		}
		// max_body_bytes 显式 0 表示不截断，必须和「没带这个字段」区分开。
		if p.Log.MaxBodyBytes != nil {
			v := *p.Log.MaxBodyBytes
			cur.Log.MaxBodyBytes = &v
		}
		if p.Log.KeepDays != nil {
			cur.Log.KeepDays = *p.Log.KeepDays
		}
	}
	if p.Recent != nil {
		if p.Recent.Enabled != nil {
			cur.Recent.Enabled = *p.Recent.Enabled
		}
		if p.Recent.Limit != nil {
			cur.Recent.Limit = *p.Recent.Limit
		}
	}

	// 监听地址要即时生效：先在新地址上起监听，绑不上就当场报错，
	// 配置与旧监听都不动，免得落盘之后重启起不来。
	// 对外服务已经停掉时只改配置，不顺手把它打开。
	prevAddr := s.currentAddr()
	listenChanged := cur.Listen != prevAddr
	if listenChanged && prevAddr != "" {
		if err := s.swapListen(cur.Listen); err != nil {
			writeErr(w, http.StatusConflict, "listen_failed", "无法监听 "+cur.Listen+"："+err.Error())
			return
		}
	}

	prevAdmin := s.adminAddr()
	adminChanged := cur.AdminListen != prevAdmin
	if adminChanged {
		if err := s.swapAdmin(cur.AdminListen); err != nil {
			if listenChanged && prevAddr != "" && s.currentAddr() != prevAddr {
				_ = s.swapListen(prevAddr)
			}
			writeErr(w, http.StatusConflict, "admin_listen_failed", "无法监听 "+cur.AdminListen+"："+err.Error())
			return
		}
	}

	if err := s.st.Replace(cur); err != nil {
		// 配置没落盘，监听也别留在新地址上。
		if listenChanged && prevAddr != "" && prevAddr != s.currentAddr() {
			_ = s.swapListen(prevAddr)
		}
		if adminChanged && prevAdmin != "" && s.adminAddr() != prevAdmin {
			_ = s.swapAdmin(prevAdmin)
		}
		writeErr(w, http.StatusBadRequest, "invalid_config", err.Error())
		return
	}
	next := s.st.Snapshot()
	s.jr.Configure(next.Log.Enabled, next.Log.Dir, next.Log.MaxBody(), next.Log.KeepDays)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"config":           next,
		"listen":           s.currentAddr(),
		"admin_listen":     s.adminAddr(),
		"restart_required": false,
	})
}

func (s *Server) handleProbeModels(w http.ResponseWriter, r *http.Request) {
	var p struct {
		BaseURL string `json:"base_url"`
		APIKey  string `json:"api_key"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&p); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	base := strings.TrimRight(strings.TrimSpace(p.BaseURL), "/")
	if base == "" {
		writeErr(w, http.StatusBadRequest, "bad_base_url", "base_url 不能为空")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	models, err := s.rt.FetchModels(ctx, base, strings.TrimSpace(p.APIKey))
	if err != nil {
		writeErr(w, http.StatusBadGateway, "probe_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": models})
}

func (s *Server) handleListUpstreams(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"upstreams": s.st.Upstreams(),
		"path":      s.st.Path(),
	})
}

// handlePutUpstream 新建或修改一只上游。修改时只覆盖请求里带了的字段：
// 少传的字段不该被零值悄悄改掉——少传 enabled 会把实例停用，
// 少传 model_concurrency 会把按模型配好的并发清空，都属于难排查的坑。
func (s *Server) handlePutUpstream(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID               string          `json:"id"`
		Name             *string         `json:"name"`
		BaseURL          *string         `json:"base_url"`
		APIKey           *string         `json:"api_key"`
		ClearAPIKey      bool            `json:"clear_api_key"`
		Concurrency      *int            `json:"concurrency"`
		ModelConcurrency *map[string]int `json:"model_concurrency"`
		DisabledModels   *[]string       `json:"disabled_models"`
		TimeoutSec       *int            `json:"timeout_sec"`
		Enabled          *bool           `json:"enabled"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		writeErr(w, http.StatusBadRequest, "bad_id", "id 不能为空")
		return
	}
	// 并发 0 是合法值，表示不限并发；负数与超过 64 的额度仍视为填错。
	if in.Concurrency != nil && (*in.Concurrency < 0 || *in.Concurrency > 64) {
		writeErr(w, http.StatusBadRequest, "invalid_concurrency", fmt.Sprintf("并发数必须在 0..64 之间（0 表示不限），当前 %d", *in.Concurrency))
		return
	}

	u := store.Upstream{ID: id, Enabled: true}
	if old, ok := s.st.Get(id); ok {
		u = *old // Get 返回深拷贝，改它不会碰到配置本体
		u.ID = id
	}
	if in.Name != nil {
		u.Name = *in.Name
	}
	if in.BaseURL != nil {
		u.BaseURL = *in.BaseURL
	}
	// 空 key 表示「沿用原值」，界面上编辑时本来就不回显密钥；
	// 想真正清空必须显式带 clear_api_key。
	if in.ClearAPIKey {
		u.APIKey = ""
	} else if in.APIKey != nil && strings.TrimSpace(*in.APIKey) != "" {
		u.APIKey = *in.APIKey
	}
	if in.Concurrency != nil {
		u.Concurrency = *in.Concurrency
	}
	if in.ModelConcurrency != nil {
		u.ModelConcurrency = *in.ModelConcurrency
	}
	// nil 表示这次不改排除列表；传了就整体覆盖（空数组代表全部恢复）。
	if in.DisabledModels != nil {
		u.DisabledModels = *in.DisabledModels
	}
	if in.TimeoutSec != nil {
		u.TimeoutSec = *in.TimeoutSec
	}
	if in.Enabled != nil {
		u.Enabled = *in.Enabled
	}

	if err := s.st.Put(&u); err != nil {
		writeErr(w, http.StatusBadRequest, "save_failed", err.Error())
		return
	}
	if saved, ok := s.st.Get(u.ID); ok {
		go s.rt.Probe(context.Background(), saved)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": u.ID})
}

func (s *Server) handleDeleteUpstream(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.st.Delete(id); err != nil {
		writeErr(w, http.StatusBadRequest, "delete_failed", err.Error())
		return
	}
	s.rt.DropUpstream(id) // 顺手清运行态与并发池，别留在内存里
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

func (s *Server) handleProbe(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	u, ok := s.st.Get(id)
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "上游不存在: "+id)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	s.rt.Probe(ctx, u)
	for _, v := range s.rt.Snapshot(s.version).Upstreams {
		if v.ID == id {
			writeJSON(w, http.StatusOK, v)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------- 插件 ----------

// maxPluginUpload 是单次安装请求的体积上限，比包内解压上限略宽一点：
// zip 已经压缩过，正常不会超过它。
const maxPluginUpload = 512 << 20

// pluginState 是插件接口的统一载荷：插件目录 + 当前全部插件。
// 每个写操作都带整份列表，界面做完动作直接重绘，不必再补一次 GET。
type pluginState struct {
	Dir     string        `json:"dir"`
	Plugins []plugin.Info `json:"plugins"`
}

func (s *Server) plugins() pluginState {
	return pluginState{Dir: s.pm.Root(), Plugins: s.pm.List()}
}

// requirePlugins 统一处理「没有插件管理器」的情况。
func (s *Server) requirePlugins(w http.ResponseWriter) bool {
	if s.pm == nil {
		writeErr(w, http.StatusNotImplemented, "plugins_unsupported", "当前进程未启用插件框架")
		return false
	}
	return true
}

func (s *Server) handlePlugins(w http.ResponseWriter, r *http.Request) {
	if !s.requirePlugins(w) {
		return
	}
	writeJSON(w, http.StatusOK, s.plugins())
}

func (s *Server) handlePluginsRescan(w http.ResponseWriter, r *http.Request) {
	if !s.requirePlugins(w) {
		return
	}
	// 扫描要逐个起进程探测，给足时间但别无限等。
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	if err := s.pm.Reload(ctx); err != nil {
		writeErr(w, http.StatusInternalServerError, "rescan_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, struct {
		OK bool `json:"ok"`
		pluginState
	}{true, s.plugins()})
}

// installResult 是一个包的处理结果。一次装多个包时，某个包失败只影响它自己。
type installResult struct {
	File    string `json:"file"`
	OK      bool   `json:"ok"`
	ID      string `json:"id,omitempty"`
	Name    string `json:"name,omitempty"`
	Version string `json:"version,omitempty"`
	Error   string `json:"error,omitempty"`
}

func (s *Server) handlePluginInstall(w http.ResponseWriter, r *http.Request) {
	if !s.requirePlugins(w) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPluginUpload+(8<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_form",
			"请用 multipart/form-data 上传插件包（字段名 file）: "+err.Error())
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}
	files := r.MultipartForm.File["file"]
	if len(files) == 0 {
		writeErr(w, http.StatusBadRequest, "no_file", "没有收到插件包")
		return
	}

	tmp, err := os.MkdirTemp("", "unionstudionode-plugin-")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "temp_failed", err.Error())
		return
	}
	defer os.RemoveAll(tmp)

	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()

	results := make([]installResult, 0, len(files))
	for i, fh := range files {
		res := installResult{File: fh.Filename}
		// 上传文件名只用来展示；落盘用序号命名，避免重名与路径穿越。
		path := filepath.Join(tmp, fmt.Sprintf("%d.zip", i))
		if err := saveUpload(fh, path); err != nil {
			res.Error = err.Error()
			results = append(results, res)
			continue
		}
		inst, err := s.pm.Install(ctx, path)
		if err != nil {
			res.Error = err.Error()
			results = append(results, res)
			continue
		}
		res.OK, res.ID, res.Name, res.Version = true, inst.ID, inst.Name, inst.Version
		results = append(results, res)
	}

	writeJSON(w, http.StatusOK, struct {
		OK      bool            `json:"ok"`
		Results []installResult `json:"results"`
		pluginState
	}{true, results, s.plugins()})
}

// saveUpload 把上传的包落到临时文件。上传体积已由 MaxBytesReader 兜住。
func saveUpload(fh *multipart.FileHeader, dst string) error {
	src, err := fh.Open()
	if err != nil {
		return fmt.Errorf("读取上传内容失败: %w", err)
	}
	defer src.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("写入临时文件失败: %w", err)
	}
	if _, err := io.Copy(out, src); err != nil {
		_ = out.Close()
		return fmt.Errorf("写入临时文件失败: %w", err)
	}
	return out.Close()
}

func (s *Server) handlePluginToggle(w http.ResponseWriter, r *http.Request) {
	if !s.requirePlugins(w) {
		return
	}
	id := r.PathValue("id")
	var p struct {
		Disabled *bool `json:"disabled"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&p); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	if p.Disabled == nil {
		writeErr(w, http.StatusBadRequest, "bad_json", "disabled 必填")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	if err := s.pm.SetEnabled(ctx, id, !*p.Disabled); err != nil {
		s.writePluginErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		OK      bool   `json:"ok"`
		ID      string `json:"id"`
		Enabled bool   `json:"enabled"`
		pluginState
	}{true, id, !*p.Disabled, s.plugins()})
}

func (s *Server) handlePluginConfig(w http.ResponseWriter, r *http.Request) {
	if !s.requirePlugins(w) {
		return
	}
	id := r.PathValue("id")
	var p struct {
		Values map[string]string `json:"values"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&p); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	if err := s.pm.SetValues(ctx, id, p.Values); err != nil {
		s.writePluginErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		OK bool   `json:"ok"`
		ID string `json:"id"`
		pluginState
	}{true, id, s.plugins()})
}

// handlePluginOp 把一次动作转给插件执行，也就是协议第 6.3 节的自定义动作入口。
func (s *Server) handlePluginOp(w http.ResponseWriter, r *http.Request) {
	if !s.requirePlugins(w) {
		return
	}
	id := r.PathValue("id")
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read_failed", err.Error())
		return
	}
	body := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			writeErr(w, http.StatusBadRequest, "bad_json", "请求体不是合法 JSON 对象")
			return
		}
	}
	op := ""
	if v, ok := body["op"]; ok {
		op = strings.TrimSpace(strings.Trim(string(v), `"`))
	}
	ctx, cancel := context.WithTimeout(r.Context(), 11*time.Minute)
	defer cancel()
	resp, err := s.pm.Call(ctx, id, op, body)
	if err != nil {
		s.writePluginErr(w, err)
		return
	}
	if !resp.OK {
		msg := strings.TrimSpace(resp.Error)
		if msg == "" {
			msg = "插件返回失败"
		}
		writeErr(w, http.StatusBadGateway, "plugin_failed", msg)
		return
	}
	// 插件没给 data 时，把整份响应体当成 data 交回去。
	out := map[string]any{"ok": true}
	if len(resp.Data) > 0 && string(resp.Data) != "null" {
		out["data"] = resp.Data
	} else {
		out["data"] = resp
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handlePluginDelete(w http.ResponseWriter, r *http.Request) {
	if !s.requirePlugins(w) {
		return
	}
	id := r.PathValue("id")
	if err := s.pm.Uninstall(id); err != nil {
		s.writePluginErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		OK bool   `json:"ok"`
		ID string `json:"id"`
		pluginState
	}{true, id, s.plugins()})
}

// writePluginErr 把管理器错误映射成 HTTP 状态码，与协议第 6.3 节对齐。
func (s *Server) writePluginErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, plugin.ErrUnknown):
		writeErr(w, http.StatusNotFound, "plugin_not_found", err.Error())
	case errors.Is(err, plugin.ErrContainer):
		writeErr(w, http.StatusNotImplemented, "plugin_no_process", err.Error())
	case errors.Is(err, plugin.ErrNotLoaded):
		writeErr(w, http.StatusConflict, "plugin_not_loaded", err.Error())
	case errors.Is(err, plugin.ErrBadParams), errors.Is(err, plugin.ErrCapability):
		writeErr(w, http.StatusBadRequest, "bad_request", err.Error())
	default:
		writeErr(w, http.StatusBadGateway, "plugin_failed", err.Error())
	}
}

// ---------- 配置导出 ----------

// ConfigSchema 是导出文件里 config 段的结构版本。字段改名、删除或语义变化时 +1；
// 只新增可选字段不用动，导入端可以忽略不认识的字段。
const ConfigSchema = 1

// exportMeta 说明这份配置产自哪个产品、哪个构建。
type exportMeta struct {
	Product      string `json:"product"`
	ProductID    string `json:"product_id"`
	Role         string `json:"role"`
	Version      string `json:"version"`
	Commit       string `json:"commit"`
	BuiltAt      string `json:"built_at"`
	ExportedAt   string `json:"exported_at"`
	ConfigSchema int    `json:"config_schema"`
	Listen       string `json:"listen,omitempty"`
	AdminListen  string `json:"admin_listen,omitempty"`
}

// exportDoc 是导出文件的整体结构：_export 是自述信息，config 是原样配置。
type exportDoc struct {
	Export exportMeta    `json:"_export"`
	Config *store.Config `json:"config"`
}

// handleExportConfig 把当前配置连同一段产品元信息打成文件下载。
// 元信息用下划线开头，与配置字段互不干扰；导入端先读 _export 判断版本再决定怎么落。
func (s *Server) handleExportConfig(w http.ResponseWriter, r *http.Request) {
	cfg := s.st.Snapshot()
	now := time.Now()
	doc := exportDoc{
		Export: exportMeta{
			Product:      "UnionStudioNode",
			ProductID:    "unionstudionode",
			Role:         "gateway",
			Version:      s.version,
			Commit:       s.commit,
			BuiltAt:      s.builtAt,
			ExportedAt:   now.UTC().Format(time.RFC3339),
			ConfigSchema: ConfigSchema,
			Listen:       s.currentAddr(), // 停着的时候为空，配置里的值在 config.listen
			AdminListen:  s.adminAddr(),
		},
		Config: cfg,
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "export_failed", err.Error())
		return
	}
	name := fmt.Sprintf("unionstudionode-%s-config-%s.json", fileSafe(s.version), now.Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(append(raw, '\n'))
}

// ---------- 配置导入 ----------

// importDoc 接受两种形状：带 _export 的导出文件，或者一份裸配置。
// 裸配置没有版本信息，导入时也就不做产品与结构版本校验。
type importDoc struct {
	Export *exportMeta   `json:"_export"`
	Config *store.Config `json:"config"`
}

// handleImportConfig 用上传的文件整体替换当前配置。
// 校验与原子落盘都由 store 负责，失败时内存和磁盘都留在原样；
// 成功后清掉不再被引用的上游运行态，并立刻重新探活，面板不必等下一个周期。
func (s *Server) handleImportConfig(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read_failed", err.Error())
		return
	}
	var doc importDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", "文件不是合法 JSON")
		return
	}
	next := doc.Config
	if next == nil {
		var plain store.Config
		if err := json.Unmarshal(raw, &plain); err != nil {
			writeErr(w, http.StatusBadRequest, "bad_json", "文件里既没有 config 段，也不是一份配置")
			return
		}
		next = &plain
	}
	if doc.Export != nil {
		if pid := strings.TrimSpace(doc.Export.ProductID); pid != "" && pid != "unionstudionode" {
			writeErr(w, http.StatusBadRequest, "wrong_product",
				fmt.Sprintf("这份文件来自 %s，不是 UnionStudioNode 的配置", doc.Export.Product))
			return
		}
		if doc.Export.ConfigSchema > ConfigSchema {
			writeErr(w, http.StatusBadRequest, "schema_too_new",
				fmt.Sprintf("配置结构版本 %d 高于当前支持的 %d", doc.Export.ConfigSchema, ConfigSchema))
			return
		}
	}

	prev := s.st.Snapshot()
	if err := s.st.Replace(next); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_config", err.Error())
		return
	}
	saved := s.st.Snapshot()

	keep := make(map[string]bool, len(saved.Upstreams))
	for _, u := range saved.Upstreams {
		keep[u.ID] = true
	}
	for _, u := range prev.Upstreams {
		if !keep[u.ID] {
			s.rt.DropUpstream(u.ID)
		}
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		s.rt.ProbeAll(ctx)
	}()

	// 文件里若带了另一个监听地址，能当场切就切；端口被占之类才退回重启。
	// 对外服务停着的时候只写配置，不顺手把它打开。
	needRestart := false
	if s.currentAddr() != "" {
		needRestart = s.swapListen(saved.Listen) != nil
	} else if s.adminAddr() == "" {
		needRestart = true
	}
	if s.adminAddr() != "" && sameBind(saved.AdminListen, saved.Listen) {
		needRestart = true
	} else if err := s.swapAdmin(saved.AdminListen); err != nil {
		needRestart = true
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"upstreams":    len(saved.Upstreams),
		"listen":       s.currentAddr(),
		"admin_listen": s.adminAddr(),
		"need_restart": needRestart,
	})
}

// swapListen 把监听切到 addr，返回错误表示没切成功（旧监听仍在原处）。
func (s *Server) swapListen(addr string) error {
	addr = strings.TrimSpace(addr)
	if s.ls == nil || addr == "" {
		return nil
	}
	return s.ls.Swap(addr)
}

// swapAdmin 切管理面板的监听地址。面板常驻，这个动作不经过开关。
func (s *Server) swapAdmin(addr string) error {
	addr = strings.TrimSpace(addr)
	if s.als == nil || addr == "" {
		return nil
	}
	return s.als.Swap(addr)
}

// fileSafe 把版本号里可能出现的非文件名安全字符去掉，避免跨平台写不出文件。
func fileSafe(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '.', r == '-', r == '_':
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "dev"
	}
	return b.String()
}

// ---------- 小工具 ----------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, kind, msg string) {
	writeJSON(w, code, map[string]any{
		"error": map[string]string{"type": kind, "message": msg},
	})
}

var hopHeaders = []string{
	"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
	"Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

func copyHeaders(dst, src http.Header) {
	for k, vs := range src {
		if isHop(k) {
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

func isHop(k string) bool {
	for _, h := range hopHeaders {
		if strings.EqualFold(k, h) {
			return true
		}
	}
	return false
}
