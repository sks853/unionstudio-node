// Package server 提供对外 OpenAI 兼容端点、管理接口与状态页。
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"strings"
	"time"

	"unionstudio/internal/journal"
	"unionstudio/internal/router"
	"unionstudio/internal/store"
)

// Server 承载 HTTP 路由。
type Server struct {
	st      *store.Store
	rt      *router.Router
	jr      *journal.Journal
	version string
	web     fs.FS
	client  *http.Client
	restart func()
}

// SetRestart 注入自重启动作；不注入时重启接口返回 501。
func (s *Server) SetRestart(fn func()) { s.restart = fn }

// New 构造 Server。web 为内嵌的前端资源。
func New(st *store.Store, rt *router.Router, jr *journal.Journal, version string, web fs.FS) *Server {
	return &Server{
		st:      st,
		rt:      rt,
		jr:      jr,
		version: version,
		web:     web,
		client: &http.Client{
			// 不设整体超时：流式响应可能持续数分钟，超时由上游与客户端控制。
			Transport: &http.Transport{
				MaxIdleConns:        64,
				MaxIdleConnsPerHost: 16,
				DisableCompression:  true,
			},
		},
	}
}

// Handler 返回完整路由表。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /v1/models", s.handleModels)
	mux.HandleFunc("GET /v1/models/{id}", s.handleModelDetail)
	mux.HandleFunc("POST /v1/{path...}", s.handleProxy)
	mux.HandleFunc("GET /v1/{path...}", s.handleProxy)

	mux.HandleFunc("GET /api/status", s.handleStatus)
	mux.HandleFunc("GET /api/events", s.handleEvents)
	mux.HandleFunc("GET /api/config", s.handleGetConfig)
	mux.HandleFunc("POST /api/config", s.handlePostConfig)
	mux.HandleFunc("GET /api/upstreams", s.handleListUpstreams)
	mux.HandleFunc("POST /api/upstreams", s.handlePutUpstream)
	mux.HandleFunc("DELETE /api/upstreams/{id}", s.handleDeleteUpstream)
	mux.HandleFunc("POST /api/upstreams/{id}/probe", s.handleProbe)
	mux.HandleFunc("POST /api/probe-models", s.handleProbeModels)
	mux.HandleFunc("POST /api/restart", s.handleRestart)

	mux.HandleFunc("GET /", s.handleIndex)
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
			OwnedBy:          "unionstudio",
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
			writeJSON(w, http.StatusOK, map[string]any{"id": mv.ID, "object": "model", "x_union": mv})
			return
		}
	}
	writeErr(w, http.StatusNotFound, "model_not_found", "没有上游提供该模型: "+id)
}

// ---------- 请求透传 ----------

const maxBody = 128 << 20 // 128 MiB，足够容纳超长上下文请求

func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "body_read_failed", err.Error())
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
			code, kind = http.StatusTooManyRequests, "slots_exhausted"
			msg = fmt.Sprintf("模型 %s 的所有槽位在 %s 内未空出", model, queue)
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
		writeErr(w, http.StatusBadRequest, "bad_path", "无法映射到上游路径: "+r.URL.Path)
		return
	}
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, bytes.NewReader(body))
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
	w.Header().Del("Content-Length")
	w.Header().Del("Content-Encoding")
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
	Log           journal.Stats `json:"log"`
	ConfigPath    string        `json:"config_path"`
	ConfigError   string        `json:"config_error"`
	ConfigErrorAt time.Time     `json:"config_error_at"`
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	msg, at := s.st.LastError()
	writeJSON(w, http.StatusOK, statusView{
		Status:        s.rt.Snapshot(s.version),
		Log:           s.jr.Stats(),
		ConfigPath:    s.st.Path(),
		ConfigError:   msg,
		ConfigErrorAt: at,
	})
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
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
			msg, at := s.st.LastError()
			raw, err := json.Marshal(statusView{
				Status:        s.rt.Snapshot(s.version),
				Log:           s.jr.Stats(),
				ConfigPath:    s.st.Path(),
				ConfigError:   msg,
				ConfigErrorAt: at,
			})
			if err != nil {
				continue
			}
			fmt.Fprintf(w, "data: %s\n\n", raw)
			flusher.Flush()
		}
	}
}

func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	msg, at := s.st.LastError()
	writeJSON(w, http.StatusOK, map[string]any{
		"config":          s.st.Snapshot(),
		"path":            s.st.Path(),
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

func (s *Server) handlePostConfig(w http.ResponseWriter, r *http.Request) {
	var p struct {
		Listen           *string             `json:"listen"`
		QueueTimeoutSec  *int                `json:"queue_timeout_sec"`
		ProbeIntervalSec *int                `json:"probe_interval_sec"`
		Log              *store.LogConfig    `json:"log"`
		Recent           *store.RecentConfig `json:"recent"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&p); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}

	cur := s.st.Snapshot()
	oldListen := cur.Listen
	if p.Listen != nil {
		cur.Listen = *p.Listen
	}
	if p.QueueTimeoutSec != nil {
		cur.QueueTimeoutSec = *p.QueueTimeoutSec
	}
	if p.ProbeIntervalSec != nil {
		cur.ProbeIntervalSec = *p.ProbeIntervalSec
	}
	if p.Log != nil {
		l := *p.Log
		// 未提供的子字段沿用当前值：max_body_bytes 为 nil 表示没带这个字段，
		// 不能当成 0（0 的含义是不截断）。
		if l.Dir == "" {
			l.Dir = cur.Log.Dir
		}
		if l.MaxBodyBytes == nil {
			l.MaxBodyBytes = cur.Log.MaxBodyBytes
		}
		cur.Log = l
	}
	if p.Recent != nil {
		cur.Recent = *p.Recent
	}

	if err := s.st.Replace(cur); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_config", err.Error())
		return
	}
	next := s.st.Snapshot()
	s.jr.Configure(next.Log.Enabled, next.Log.Dir, next.Log.MaxBody(), next.Log.KeepDays)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"config":           next,
		"restart_required": next.Listen != oldListen,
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

func (s *Server) handlePutUpstream(w http.ResponseWriter, r *http.Request) {
	var u store.Upstream
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&u); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", err.Error())
		return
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

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	raw, err := fs.ReadFile(s.web, "web/index.html")
	if err != nil {
		http.Error(w, "前端资源缺失", http.StatusInternalServerError)
		log.Printf("读取前端失败: %v", err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(raw)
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
