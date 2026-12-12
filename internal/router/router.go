// Package router 负责上游探活、模型聚合与并发调度。
package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"unionstudionode/internal/store"
)

// ErrNoUpstream 表示没有任何上游提供该模型。
var ErrNoUpstream = errors.New("没有可用上游提供该模型")

// ErrBusy 表示所有候选上游的并发在等待窗口内都没有空出。
var ErrBusy = errors.New("并发已满，排队超时")

// maxModelsBody 是探活响应体的读取上界，防止异常上游把内存打满。
const maxModelsBody = 8 << 20

// State 是单个上游的运行态。
type State struct {
	ID        string    `json:"id"`
	Healthy   bool      `json:"healthy"`
	Models    []string  `json:"models"`
	LatencyMS int64     `json:"latency_ms"`
	LastError string    `json:"last_error"`
	LastProbe time.Time `json:"last_probe"`
	fails     int
}

// Route 是聚合视图里的一条上游记录。
type Route struct {
	UpstreamID   string `json:"upstream_id"`
	UpstreamName string `json:"upstream_name"`
	Concurrency  int    `json:"concurrency"`
	Inflight     int    `json:"inflight"`
}

// ModelView 是聚合后的模型条目。
type ModelView struct {
	ID          string  `json:"id"`
	Concurrency int     `json:"concurrency"` // 所有上游并发之和
	Inflight    int     `json:"inflight"`
	Routes      []Route `json:"routes"`
}

// pool 是一个 (上游, 模型) 的并发池。
// 额度可以在运行中调整：扩容立即生效，缩容后在飞请求自然排空，不打断已有请求。
type pool struct {
	max      atomic.Int32
	inflight atomic.Int32
	waiting  atomic.Int32

	mu   sync.Mutex
	wake chan struct{} // 并发空出时关闭并替换，用于广播唤醒排队者
}

func newPool(cap int) *pool {
	p := &pool{wake: make(chan struct{})}
	p.max.Store(int32(cap))
	return p
}

// setCap 调整该池的并发额度。
func (p *pool) setCap(cap int) { p.max.Store(int32(cap)) }

func (p *pool) tryAcquire() bool {
	for {
		cur := p.inflight.Load()
		// max <= 0 表示不限并发：只统计在飞数，不做准入限制。
		if max := p.max.Load(); max > 0 && cur >= max {
			return false
		}
		if p.inflight.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

// loadRatio 返回池的负载率，供多上游择优。额度为 0（不限）时按 0 处理，
// 避免 0/0 得到 NaN 让排序彻底失效。
func (p *pool) loadRatio() float64 {
	m := p.max.Load()
	if m <= 0 {
		return 0
	}
	return float64(p.inflight.Load()) / float64(m)
}

func (p *pool) acquire(ctx context.Context) error {
	p.waiting.Add(1)
	defer p.waiting.Add(-1)
	for {
		if p.tryAcquire() {
			return nil
		}
		// 必须在锁内再试一次再挂起：release 是「先减 inflight、再加锁关通道」，
		// 若在两次尝试之间恰好发生一次释放，锁外读取到的会是新通道，
		// 于是明明有空位却一直等到队列超时（丢失唤醒）。
		p.mu.Lock()
		if p.tryAcquire() {
			p.mu.Unlock()
			return nil
		}
		wake := p.wake
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wake:
		}
	}
}

func (p *pool) release() {
	p.inflight.Add(-1)
	p.mu.Lock()
	close(p.wake)
	p.wake = make(chan struct{})
	p.mu.Unlock()
}

// Recent 是最近一次请求的记录。
type Recent struct {
	At         time.Time `json:"at"`
	Model      string    `json:"model"`
	UpstreamID string    `json:"upstream_id"`
	Path       string    `json:"path"`
	Status     int       `json:"status"`
	QueueMS    int64     `json:"queue_ms"`
	TTFTms     int64     `json:"ttft_ms"`
	DurationMS int64     `json:"duration_ms"`
	Bytes      int64     `json:"bytes"`
	Error      string    `json:"error,omitempty"`
	Stream     bool      `json:"stream"`
}

// InflightReq 是一条进行中的请求。它让面板在请求结束前就能看到东西。
type InflightReq struct {
	ID         string
	Model      string
	Path       string
	UpstreamID string
	StartedAt  time.Time
	Stream     bool
	bytes      atomic.Int64
}

// InflightView 是进行中请求的只读快照。
type InflightView struct {
	ID         string    `json:"id"`
	Model      string    `json:"model"`
	Path       string    `json:"path"`
	UpstreamID string    `json:"upstream_id"`
	Stream     bool      `json:"stream"`
	StartedAt  time.Time `json:"started_at"`
	ElapsedMS  int64     `json:"elapsed_ms"`
	Bytes      int64     `json:"bytes"`
}

// Router 是调度核心。
type Router struct {
	st     *store.Store
	client *http.Client
	start  time.Time

	mu     sync.RWMutex
	states map[string]*State
	pools  map[string]*pool // key: upstreamID + "\x00" + model

	logMu  sync.Mutex
	recent []Recent

	flight   map[string]*InflightReq // 进行中的请求
	seq      atomic.Uint64
	reqTotal atomic.Int64 // 已开始
	reqDone  atomic.Int64 // 已完成
}

// New 创建调度器。
func New(st *store.Store) *Router {
	return &Router{
		st:     st,
		client: &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 16}},
		start:  time.Now(),
		states: map[string]*State{},
		pools:  map[string]*pool{},
		recent: make([]Recent, 0, 256),
		flight: map[string]*InflightReq{},
	}
}

// Begin 登记一条进行中的请求，返回的句柄必须在请求结束时交给 End。
func (r *Router) Begin(model, path string) *InflightReq {
	ir := &InflightReq{
		ID:        fmt.Sprintf("r%d", r.seq.Add(1)),
		Model:     model,
		Path:      path,
		StartedAt: time.Now(),
	}
	r.reqTotal.Add(1)
	r.mu.Lock()
	r.flight[ir.ID] = ir
	r.mu.Unlock()
	return ir
}

// SetUpstream 记录这条请求最终落到了哪个上游。
func (r *Router) SetUpstream(ir *InflightReq, upstreamID string) {
	if ir == nil {
		return
	}
	r.mu.Lock()
	ir.UpstreamID = upstreamID
	r.mu.Unlock()
}

// AddBytes 累计已回写给客户端的字节数，走原子操作，不做加锁。
func (r *Router) AddBytes(ir *InflightReq, n int64) {
	if ir == nil || n <= 0 {
		return
	}
	ir.bytes.Add(n)
}

// SetStream 标记这条请求是否为流式响应。
func (r *Router) SetStream(ir *InflightReq, stream bool) {
	if ir == nil {
		return
	}
	r.mu.Lock()
	ir.Stream = stream
	r.mu.Unlock()
}

// End 结束登记。记录 Recent 由调用方负责。
func (r *Router) End(ir *InflightReq) {
	if ir == nil {
		return
	}
	r.mu.Lock()
	delete(r.flight, ir.ID)
	r.mu.Unlock()
}

// Inflight 返回进行中请求的快照，最新的在前。
func (r *Router) Inflight() []InflightView {
	now := time.Now()
	r.mu.RLock()
	out := make([]InflightView, 0, len(r.flight))
	for _, ir := range r.flight {
		out = append(out, InflightView{
			ID:         ir.ID,
			Model:      ir.Model,
			Path:       ir.Path,
			UpstreamID: ir.UpstreamID,
			Stream:     ir.Stream,
			StartedAt:  ir.StartedAt,
			ElapsedMS:  now.Sub(ir.StartedAt).Milliseconds(),
			Bytes:      ir.bytes.Load(),
		})
	}
	r.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt.After(out[j].StartedAt) })
	return out
}

// Start 启动探活循环。
func (r *Router) Start(ctx context.Context) {
	go func() {
		for {
			r.ProbeAll(ctx)
			interval := time.Duration(r.st.Snapshot().ProbeIntervalSec) * time.Second
			if interval <= 0 {
				interval = 5 * time.Second
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(interval):
			}
		}
	}()
}

// ProbeAll 对所有上游探活一次。
// 并发探活：串行时 N 台上游最坏要 N×5 秒，探活周期会被拉长到没有意义。
func (r *Router) ProbeAll(ctx context.Context) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, probeConcurrency)
	for _, u := range r.st.Upstreams() {
		if !u.Enabled {
			r.mu.Lock()
			if s, ok := r.states[u.ID]; ok {
				s.Healthy = false
				s.Models = nil
				s.LastError = "已禁用"
			}
			r.mu.Unlock()
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(u *store.Upstream) {
			defer wg.Done()
			defer func() { <-sem }()
			r.Probe(ctx, u)
		}(u)
	}
	wg.Wait()
}

// probeConcurrency 是并行探活的最大并发数。
const probeConcurrency = 8

// Probe 对单个上游探活，并同步并发容量。
func (r *Router) Probe(ctx context.Context, u *store.Upstream) {
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	models, latency, err := r.fetchModels(pctx, u)

	r.mu.Lock()
	defer r.mu.Unlock()

	s, ok := r.states[u.ID]
	if !ok {
		s = &State{ID: u.ID}
		r.states[u.ID] = s
	}
	s.LastProbe = time.Now()
	if err != nil {
		s.fails++
		s.LastError = err.Error()
		if s.fails >= 2 {
			s.Healthy = false
			s.Models = nil
		}
		return
	}
	s.fails = 0
	s.Healthy = true
	// 作者在弹层里移除过的模型不进入可用池：模型列表按排除列表过滤后再下发与建池。
	live := make([]string, 0, len(models))
	for _, m := range models {
		if u.DisabledModel(m) {
			continue
		}
		live = append(live, m)
	}
	s.Models = live
	s.LatencyMS = latency.Milliseconds()
	s.LastError = ""

	// 并发容量跟随配置与模型集合变化重建；额度按 (实例, 模型) 取，
	// 同一实例上不同模型的并行度可以不同。已有池就地调整额度，不打断在飞请求。
	want := map[string]bool{}
	for _, m := range live {
		want[m] = true
		key := u.ID + "\x00" + m
		c := u.ConcurrencyFor(m)
		if p, ok := r.pools[key]; ok {
			p.setCap(c)
		} else {
			r.pools[key] = newPool(c)
		}
	}
	// 清理已不存在的模型；但曾经配置过额度的模型即使暂时失联也保留并发池，
	// 恢复后直接沿用，不用重新配置。被排除的模型一律删池，恢复时重新建。
	prefix := u.ID + "\x00"
	for key := range r.pools {
		if len(key) <= len(prefix) || key[:len(prefix)] != prefix {
			continue
		}
		m := key[len(prefix):]
		if want[m] {
			continue
		}
		if u.DisabledModel(m) {
			delete(r.pools, key)
			continue
		}
		if _, configured := u.ModelConcurrency[m]; !configured {
			delete(r.pools, key)
		}
	}
}

// FetchModels 用给定的地址与密钥拉一次模型列表，供新建上游时预览。
func (r *Router) FetchModels(ctx context.Context, baseURL, apiKey string) ([]string, error) {
	models, _, err := r.fetchModels(ctx, &store.Upstream{BaseURL: baseURL, APIKey: apiKey})
	return models, err
}

func (r *Router) fetchModels(ctx context.Context, u *store.Upstream) ([]string, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.BaseURL+"/models", nil)
	if err != nil {
		return nil, 0, err
	}
	if u.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+u.APIKey)
	}
	start := time.Now()
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("探活返回 %d", resp.StatusCode)
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []struct {
			ID string `json:"id"`
		} `json:"models"`
		Error json.RawMessage `json:"error"`
	}
	// 上游返回的模型列表正常只有几 KB，限一个上界避免异常响应把内存吃满。
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxModelsBody)).Decode(&payload); err != nil {
		return nil, 0, fmt.Errorf("返回内容不是 JSON：%w", err)
	}
	rows := payload.Data
	if rows == nil {
		rows = payload.Models
	}
	// 200 但既没有 data 也没有 models，说明打到的不是模型列表接口。
	// 最常见的写法错误是 Base URL 少了 /v1，直接报空列表会让人以为是上游没加载模型。
	if rows == nil {
		if len(payload.Error) > 0 {
			return nil, 0, fmt.Errorf("上游返回的不是模型列表（%s），Base URL 通常要以 /v1 结尾", clipJSON(payload.Error, 200))
		}
		return nil, 0, errors.New("响应里没有 data/models 字段，Base URL 通常要以 /v1 结尾")
	}
	out := make([]string, 0, len(rows))
	for _, d := range rows {
		out = append(out, d.ID)
	}
	sort.Strings(out)
	return out, time.Since(start), nil
}

// clipJSON 把上游的错误字段压成一行短文本，过长就截断。
func clipJSON(raw json.RawMessage, max int) string {
	s := strings.TrimSpace(string(raw))
	s = strings.Trim(s, `"`)
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > max {
		s = s[:max] + "…"
	}
	return s
}

// Models 返回聚合后的模型视图。
func (r *Router) Models() []ModelView {
	ups := r.st.Snapshot().Upstreams // 先取快照再拿锁，避免在持有 r.mu 时去拿配置锁
	r.mu.RLock()
	defer r.mu.RUnlock()

	byModel := map[string]*ModelView{}
	for _, u := range ups {
		if !u.Enabled {
			continue
		}
		s := r.states[u.ID]
		if s == nil || !s.Healthy {
			continue
		}
		for _, m := range s.Models {
			mv, ok := byModel[m]
			if !ok {
				mv = &ModelView{ID: m}
				byModel[m] = mv
			}
			inflight := 0
			if p, ok := r.pools[u.ID+"\x00"+m]; ok {
				inflight = int(p.inflight.Load())
			}
			conc := u.ConcurrencyFor(m)
			mv.Concurrency += conc
			mv.Inflight += inflight
			mv.Routes = append(mv.Routes, Route{
				UpstreamID:   u.ID,
				UpstreamName: u.Name,
				Concurrency:  conc,
				Inflight:     inflight,
			})
		}
	}
	out := make([]ModelView, 0, len(byModel))
	for _, mv := range byModel {
		sort.Slice(mv.Routes, func(i, j int) bool { return mv.Routes[i].UpstreamID < mv.Routes[j].UpstreamID })
		out = append(out, *mv)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// HasModel 判断聚合视图里是否存在该模型。
func (r *Router) HasModel(model string) bool {
	for _, m := range r.Models() {
		if m.ID == model {
			return true
		}
	}
	return false
}

// Acquire 为一次请求选定上游并占用一个并发。返回的 release 必须调用。
func (r *Router) Acquire(ctx context.Context, model string) (*store.Upstream, func(), error) {
	type cand struct {
		u *store.Upstream
		p *pool
	}
	ups := r.st.Snapshot().Upstreams // 先取快照，别在持锁时去拿配置锁
	r.mu.RLock()
	cands := make([]cand, 0, 4)
	for _, u := range ups {
		if !u.Enabled {
			continue
		}
		s := r.states[u.ID]
		if s == nil || !s.Healthy {
			continue
		}
		has := false
		for _, m := range s.Models {
			if m == model {
				has = true
				break
			}
		}
		if !has {
			continue
		}
		if p, ok := r.pools[u.ID+"\x00"+model]; ok {
			cands = append(cands, cand{u: u, p: p})
		}
	}
	r.mu.RUnlock()

	if len(cands) == 0 {
		return nil, nil, ErrNoUpstream
	}

	// 两轮：先挑负载率最低且能立刻拿到的，再退化为排队等待。
	sort.Slice(cands, func(i, j int) bool {
		return cands[i].p.loadRatio() < cands[j].p.loadRatio()
	})
	for _, c := range cands {
		if c.p.tryAcquire() {
			return c.u, c.p.release, nil
		}
	}
	// 只有一个上游时挂在它的唤醒通道上等待，最省事。
	if len(cands) == 1 {
		if err := cands[0].p.acquire(ctx); err != nil {
			return nil, nil, ErrBusy
		}
		return cands[0].u, cands[0].p.release, nil
	}
	// 多个上游时不能只等第一个池的唤醒：其他上游释放并发不会通知到这里，
	// 会出现「明明有别的上游空着，却一直等到排队超时」。改为轮流试每一个。
	tick := time.NewTicker(queuePollInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, nil, ErrBusy
		case <-tick.C:
			for _, c := range cands {
				if c.p.tryAcquire() {
					return c.u, c.p.release, nil
				}
			}
		}
	}
}

// queuePollInterval 是多上游排队时的重试间隔。
const queuePollInterval = 20 * time.Millisecond

// Record 记录一次已完成请求。是否记录与保留条数由配置里的 recent 段决定。
func (r *Router) Record(rec Recent) {
	r.reqDone.Add(1)
	rc := r.st.Snapshot().Recent
	if !rc.Enabled {
		return
	}
	limit := rc.Limit
	if limit <= 0 {
		limit = store.DefaultRecentLimit
	}
	r.logMu.Lock()
	defer r.logMu.Unlock()
	r.recent = append(r.recent, rec)
	if len(r.recent) > limit {
		r.recent = r.recent[len(r.recent)-limit:]
	}
}

// DropUpstream 清掉某个上游的运行态与并发池。删除上游时调用，
// 否则这些状态会随配置里已不存在的 ID 一直留在内存里。
func (r *Router) DropUpstream(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.states, id)
	prefix := id + "\x00"
	for key := range r.pools {
		if len(key) > len(prefix) && key[:len(prefix)] == prefix {
			delete(r.pools, key)
		}
	}
}

// Metrics 返回统计计数：已开始数、已完成数、运行时长。
func (r *Router) Metrics() (started, done int64, uptime time.Duration) {
	return r.reqTotal.Load(), r.reqDone.Load(), time.Since(r.start)
}

// Status 生成给前端用的完整快照。
type Status struct {
	Version       string         `json:"version"`
	Listen        string         `json:"listen"`
	UptimeSec     int64          `json:"uptime_sec"`
	Requests      int64          `json:"requests_total"` // 已开始
	RequestsDone  int64          `json:"requests_done"`  // 已完成
	RecentEnabled bool           `json:"recent_enabled"`
	RecentLimit   int            `json:"recent_limit"`
	Upstreams     []UpstreamView `json:"upstreams"`
	Models        []ModelView    `json:"models"`
	Inflight      []InflightView `json:"inflight"`
	Recent        []Recent       `json:"recent"`
}

// UpstreamView 是上游的运行态快照。
type UpstreamView struct {
	store.Upstream
	Healthy  bool           `json:"healthy"`
	Models   []string       `json:"models"`
	Lost     []string       `json:"lost_models"` // 配置过但当前上游不再提供的模型
	Inflight map[string]int `json:"inflight"`
	LastErr  string         `json:"last_error"`
	Latency  int64          `json:"latency_ms"`
}

// Snapshot 汇总状态。
func (r *Router) Snapshot(version string) Status {
	cfg := r.st.Snapshot()
	models := r.Models()

	r.mu.RLock()
	views := make([]UpstreamView, 0, len(cfg.Upstreams))
	for _, u := range cfg.Upstreams {
		v := UpstreamView{Upstream: *u, Inflight: map[string]int{}}
		if s := r.states[u.ID]; s != nil {
			v.Healthy = s.Healthy
			v.Models = append([]string{}, s.Models...)
			v.LastErr = s.LastError
			v.Latency = s.LatencyMS
		}
		// 配置过额度、但这台实例当前不再提供的模型：保留设置，标记失联。
		if len(u.ModelConcurrency) > 0 {
			live := make(map[string]bool, len(v.Models))
			for _, m := range v.Models {
				live[m] = true
			}
			for m := range u.ModelConcurrency {
				if u.DisabledModel(m) {
					continue // 主动排除的模型不算失联
				}
				if !live[m] {
					v.Lost = append(v.Lost, m)
				}
			}
			sort.Strings(v.Lost)
		}
		for key, p := range r.pools {
			if len(key) > len(u.ID) && key[:len(u.ID)] == u.ID && key[len(u.ID)] == 0 {
				if n := int(p.inflight.Load()); n > 0 {
					v.Inflight[key[len(u.ID)+1:]] = n
				}
			}
		}
		views = append(views, v)
	}
	r.mu.RUnlock()

	recent := []Recent{}
	if cfg.Recent.Enabled {
		r.logMu.Lock()
		recent = append(recent, r.recent...)
		r.logMu.Unlock()
		// 最新的在前
		for i, j := 0, len(recent)-1; i < j; i, j = i+1, j-1 {
			recent[i], recent[j] = recent[j], recent[i]
		}
		// 单次下发给页面的条数上限，避免高频请求把页面拖死。
		if len(recent) > StatusRecentCap {
			recent = recent[:StatusRecentCap]
		}
	}

	limit := cfg.Recent.Limit
	started, done, uptime := r.Metrics()
	return Status{
		Version:       version,
		Listen:        cfg.Listen,
		UptimeSec:     int64(uptime.Seconds()),
		Requests:      started,
		RequestsDone:  done,
		RecentEnabled: cfg.Recent.Enabled,
		RecentLimit:   limit,
		Upstreams:     views,
		Models:        models,
		Inflight:      r.Inflight(),
		Recent:        recent,
	}
}

// StatusRecentCap 是单次 /api/status 下发的最多请求条数。
const StatusRecentCap = 200
