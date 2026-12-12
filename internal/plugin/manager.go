package plugin

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"unionstudionode/internal/store"
)

// 管理器里的时长与并发上限。
const (
	// describeCap 是探测的时长上限：探测只确认「能跑」，不该按单次调用的 600 秒等。
	describeCap = 15 * time.Second
	// reloadCap 是启停、改参数、装完之后立即探测的上限，用户正等这一步。
	reloadCap = 8 * time.Second
	// describeParallel 是同时探测的插件数。
	describeParallel = 8
	// offlineCooldown 是插件自报连不上上游之后的冷却时间，与协议第 5 节一致。
	offlineCooldown = 20 * time.Second
)

// 管理器对外暴露的几种失败，服务层据此挑 HTTP 状态码。
var (
	// ErrUnknown 表示没有这个插件。
	ErrUnknown = errors.New("没有这个插件")
	// ErrContainer 表示该形态不起进程，不能执行动作。
	ErrContainer = errors.New("该插件形态不起进程")
	// ErrNotLoaded 表示插件没加载起来，错误信息里带原因。
	ErrNotLoaded = errors.New("插件未加载")
	// ErrBadParams 表示请求本身不合法。
	ErrBadParams = errors.New("请求不合法")
	// ErrCapability 表示插件没有声明这个能力。
	ErrCapability = errors.New("插件未声明该能力")
)

// builtinOps 是协议认识的内置操作，其余都是自定义动作。
var builtinOps = map[string]bool{
	"describe": true,
	"search":   true,
	"files":    true,
	"resolve":  true,
	"detail":   true,
	"siblings": true,
	"logo":     true,
}

// FieldInfo 是一项参数的声明加上它的当前值（凭据类只有末四位）。
type FieldInfo struct {
	Field
	Value string `json:"value"`
}

// Info 是一个插件对外的完整描述，服务层原样交给界面。
type Info struct {
	ID          string      `json:"id"`
	Name        string      `json:"name"`
	Version     string      `json:"version"`
	Description string      `json:"description"`
	Kind        string      `json:"kind"`
	Container   string      `json:"container"`
	UIMode      string      `json:"ui_mode"`
	UILayout    string      `json:"ui_layout"`
	Enabled     bool        `json:"enabled"`
	Loaded      bool        `json:"loaded"`
	Capable     []string    `json:"capable"`
	Offline     bool        `json:"offline"`
	OfflineMsg  string      `json:"offline_msg"`
	Error       string      `json:"error"`
	Entry       string      `json:"entry"`
	Dir         string      `json:"dir"`
	TimeoutSec  int         `json:"timeout_sec"`
	CheckedAt   time.Time   `json:"checked_at"`
	Fields      []FieldInfo `json:"fields"`
	Notices     []Notice    `json:"notices"`
	Progress    *Progress   `json:"progress,omitempty"`
}

// Installed 是一次安装的结果。
type Installed struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Version string `json:"version"`
}

// entry 是管理器里一个插件的运行态。清单与探测结果都可能被并发读写，
// 因此由自己的锁保护；items 这张表由管理器的锁保护。
type entry struct {
	mu sync.Mutex

	id       string
	dir      string
	manifest *Manifest
	loadErr  string // 清单层的问题：读不出来、id 与目录名不一致、本期不加载

	enabled bool
	values  map[string]string

	loaded       bool
	descErr      string
	name         string
	version      string
	capable      []string
	checkedAt    time.Time
	offlineUntil time.Time
	offlineMsg   string

	state *hostState
}

// needsDescribe 判断这个插件现在是否该起进程探一次。
func (e *entry) needsDescribe() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.loadErr == "" && e.enabled && e.manifest != nil &&
		e.manifest.Kind != KindContainer && e.manifest.Entry != ""
}

// Manager 管一个插件目录下的全部插件：扫描、探测、调用、安装与移除。
type Manager struct {
	root string
	st   *store.Store
	now  func() time.Time

	mu      sync.RWMutex
	items   map[string]*entry
	applied string // 上次应用过的插件配置指纹，用来判断配置文件改动要不要重建
}

// New 构造管理器。root 一般是 <配置文件所在目录>/plugins。
func New(root string, st *store.Store) *Manager {
	return &Manager{root: root, st: st, now: time.Now, items: map[string]*entry{}}
}

// Root 返回插件目录。
func (m *Manager) Root() string { return m.root }

// Reload 重新扫描目录并逐个探测。
func (m *Manager) Reload(ctx context.Context) error {
	cfgs := m.configMap()
	items, err := m.scan(cfgs)
	if err != nil {
		return err
	}
	m.mu.Lock()
	for id, e := range items {
		if old, ok := m.items[id]; ok {
			// 通知、进度、限流窗口属于插件本身，重新扫描不该把它们清空。
			e.state = old.state
			e.checkedAt = old.checkedAt
		}
	}
	m.items = items
	m.applied = fingerprint(cfgs)
	m.mu.Unlock()

	m.describeAll(ctx, items, describeCap)
	return nil
}

// SyncConfig 在配置文件变化后调用：插件配置没变就什么都不做。
func (m *Manager) SyncConfig(ctx context.Context) {
	cfgs := m.configMap()
	m.mu.RLock()
	same := fingerprint(cfgs) == m.applied
	m.mu.RUnlock()
	if same {
		return
	}
	if err := m.Reload(ctx); err != nil {
		log.Printf("[插件] 重新加载失败: %v", err)
	}
}

// List 返回全部插件，按 id 排序。
func (m *Manager) List() []Info {
	m.mu.RLock()
	items := make([]*entry, 0, len(m.items))
	for _, e := range m.items {
		items = append(items, e)
	}
	m.mu.RUnlock()

	now := m.now()
	out := make([]Info, 0, len(items))
	for _, e := range items {
		out = append(out, e.info(now))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Info 返回单个插件的描述。
func (m *Manager) Info(id string) (Info, bool) {
	m.mu.RLock()
	e := m.items[id]
	m.mu.RUnlock()
	if e == nil {
		return Info{}, false
	}
	return e.info(m.now()), true
}

// Call 把一个操作转给插件执行。
//
// body 是 HTTP 请求体里除 op 之外的字段：内置操作认识的字段进请求帧的
// 固定字段，其余原样塞进 args，平台不解释它们的含义。
func (m *Manager) Call(ctx context.Context, id, op string, body map[string]json.RawMessage) (*Response, error) {
	op = strings.ToLower(strings.TrimSpace(op))
	if op == "" {
		return nil, fmt.Errorf("%w：op 不能为空", ErrBadParams)
	}
	e := m.lookup(id)
	if e == nil {
		return nil, fmt.Errorf("%w: %s", ErrUnknown, id)
	}

	e.mu.Lock()
	mf := e.manifest
	enabled := e.enabled
	loaded := e.loaded
	descErr := e.descErr
	loadErr := e.loadErr
	capable := append([]string(nil), e.capable...)
	e.mu.Unlock()

	switch {
	case mf == nil || loadErr != "":
		reason := loadErr
		if reason == "" {
			reason = "清单不可用"
		}
		return nil, fmt.Errorf("%w：%s", ErrNotLoaded, reason)
	case mf.Kind == KindContainer:
		return nil, fmt.Errorf("%w：容器形态只读清单", ErrContainer)
	case !enabled:
		return nil, fmt.Errorf("%w：已停用", ErrNotLoaded)
	case !loaded:
		if descErr == "" {
			descErr = "未探测"
		}
		return nil, fmt.Errorf("%w：%s", ErrNotLoaded, descErr)
	case !opAllowed(op, capable):
		return nil, fmt.Errorf("%w: %s", ErrCapability, op)
	}

	req := Request{Op: op}
	args := make(map[string]json.RawMessage, len(body))
	for k, v := range body {
		if k == "op" || len(v) == 0 {
			continue
		}
		switch k {
		case "query":
			req.Query = rawString(v)
		case "page":
			req.Page = rawInt(v)
		case "size":
			req.Size = rawInt(v)
		case "repo":
			req.Repo = rawString(v)
		case "file":
			req.File = rawString(v)
		case "owner":
			req.Owner = rawString(v)
		default:
			args[k] = v
		}
	}
	if len(args) > 0 {
		raw, err := json.Marshal(args)
		if err != nil {
			return nil, fmt.Errorf("%w：args 无法序列化", ErrBadParams)
		}
		req.Args = raw
	}

	e.mu.Lock()
	values := copyMap(e.values)
	e.mu.Unlock()

	r := &Runner{
		Dir:     e.dir,
		Entry:   mf.Entry,
		Args:    mf.Args,
		Timeout: mf.Timeout(),
		Env:     ConfigEnv(mf.Config, values),
	}
	resp, stderr, err := r.Call(ctx, req, m.hostFor(e))
	if err != nil {
		if s := firstLine(stderr); s != "" {
			return nil, fmt.Errorf("%w · %s", err, s)
		}
		return nil, err
	}

	// 离线标记只由插件响应里的 offline 产生，普通业务错误不算离线。
	e.mu.Lock()
	now := m.now()
	switch {
	case resp.Offline:
		e.offlineUntil = now.Add(offlineCooldown)
		e.offlineMsg = strings.TrimSpace(resp.Error)
		if e.offlineMsg == "" {
			e.offlineMsg = "插件报告连不上上游"
		}
	case resp.OK:
		e.offlineUntil = time.Time{}
		e.offlineMsg = ""
	}
	e.mu.Unlock()
	return resp, nil
}

// SetEnabled 启用或停用一个插件：只改配置，插件目录与参数都保留。
func (m *Manager) SetEnabled(ctx context.Context, id string, enabled bool) error {
	if m.lookup(id) == nil {
		return fmt.Errorf("%w: %s", ErrUnknown, id)
	}
	cfg, ok := m.st.PluginConfig(id)
	if !ok {
		cfg = store.PluginConfig{ID: id}
	}
	cfg.Disabled = !enabled
	if err := m.st.PutPlugin(cfg); err != nil {
		return err
	}
	m.reloadOne(ctx, id)
	return nil
}

// SetValues 保存参数。空值与打码值表示沿用原值，界面上不回显密钥。
func (m *Manager) SetValues(ctx context.Context, id string, in map[string]string) error {
	if m.lookup(id) == nil {
		return fmt.Errorf("%w: %s", ErrUnknown, id)
	}
	cfg, ok := m.st.PluginConfig(id)
	if !ok {
		cfg = store.PluginConfig{ID: id}
	}
	e := m.lookup(id)
	e.mu.Lock()
	mf := e.manifest
	e.mu.Unlock()
	if mf == nil {
		return fmt.Errorf("%w：清单不可用", ErrNotLoaded)
	}
	merged, _ := mergeValues(mf.Config, cfg.Values, in)
	cfg.ID = id
	cfg.Values = merged
	if err := m.st.PutPlugin(cfg); err != nil {
		return err
	}
	m.reloadOne(ctx, id)
	return nil
}

// Install 从一个 zip 包装入（或升级）插件：解压到 plugins/<id>/，
// 已存在同 id 就整体替换，参数与停用状态保留。
func (m *Manager) Install(ctx context.Context, zipPath string) (Installed, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return Installed{}, fmt.Errorf("不是合法的 zip 包: %w", err)
	}
	defer zr.Close()
	pkg, err := ReadPackage(&zr.Reader)
	if err != nil {
		return Installed{}, err
	}
	if err := os.MkdirAll(m.root, 0o755); err != nil {
		return Installed{}, fmt.Errorf("无法创建插件目录: %w", err)
	}
	staging, err := os.MkdirTemp(m.root, ".staging-")
	if err != nil {
		return Installed{}, err
	}
	// 解压目录以点开头，扫描会跳过它；无论如何都在这里清掉。
	defer os.RemoveAll(staging)
	if err := pkg.Extract(staging); err != nil {
		return Installed{}, err
	}
	_ = os.Chmod(staging, 0o755)
	// 落到磁盘后再校验一次：entry 必须真实存在，不能只信包里的声明。
	mf, err := LoadManifest(staging)
	if err != nil {
		return Installed{}, err
	}
	// Windows 上打的包带不齐 POSIX 执行位，落盘后给 entry 补一份，
	// 否则装到 Linux 上会以「无法启动插件进程」告终。
	_ = os.Chmod(filepath.Join(staging, filepath.FromSlash(mf.Entry)), 0o755)

	target := filepath.Join(m.root, mf.ID)
	backup := ""
	if _, err := os.Stat(target); err == nil {
		backup = target + ".old"
		_ = os.RemoveAll(backup)
		if err := os.Rename(target, backup); err != nil {
			return Installed{}, fmt.Errorf("无法替换已有插件目录: %w", err)
		}
	}
	if err := os.Rename(staging, target); err != nil {
		if backup != "" {
			_ = os.Rename(backup, target)
		}
		return Installed{}, fmt.Errorf("安装目录落位失败: %w", err)
	}
	if backup != "" {
		_ = os.RemoveAll(backup)
	}
	if _, ok := m.st.PluginConfig(mf.ID); !ok {
		if err := m.st.PutPlugin(store.PluginConfig{ID: mf.ID}); err != nil {
			return Installed{}, fmt.Errorf("写入插件配置失败: %w", err)
		}
	}

	m.reloadOne(ctx, mf.ID)
	if info, ok := m.Info(mf.ID); ok {
		return Installed{ID: mf.ID, Name: info.Name, Version: info.Version}, nil
	}
	return Installed{ID: mf.ID, Name: mf.Name, Version: mf.Version}, nil
}

// Uninstall 移除插件：先摘配置，再删目录。目录不会删到插件目录之外去。
func (m *Manager) Uninstall(id string) error {
	if !validID(id) {
		return fmt.Errorf("%w：插件 id 不合法", ErrBadParams)
	}
	target := filepath.Join(m.root, id)
	if !within(m.root, target) {
		return fmt.Errorf("%w：路径越界", ErrBadParams)
	}
	_, statErr := os.Stat(target)
	_, hasCfg := m.st.PluginConfig(id)
	if statErr != nil && !hasCfg {
		return fmt.Errorf("%w: %s", ErrUnknown, id)
	}
	if statErr == nil {
		if err := os.RemoveAll(target); err != nil {
			return fmt.Errorf("删除插件目录失败: %w", err)
		}
	}
	if hasCfg {
		if err := m.st.DeletePlugin(id); err != nil {
			return err
		}
	}
	m.mu.Lock()
	delete(m.items, id)
	m.mu.Unlock()
	return nil
}

// ---------- 内部实现 ----------

func (m *Manager) lookup(id string) *entry {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.items[id]
}

func (m *Manager) configMap() map[string]store.PluginConfig {
	out := map[string]store.PluginConfig{}
	if m.st == nil {
		return out
	}
	for _, p := range m.st.PluginConfigs() {
		if p != nil {
			out[p.ID] = *p
		}
	}
	return out
}

// scan 读插件目录，建出运行态表。只读清单，不启动进程。
func (m *Manager) scan(cfgs map[string]store.PluginConfig) (map[string]*entry, error) {
	// 目录不存在时建一个空目录：这是文档里写明的投放位置，
	// 建出来比让用户自己猜路径省事，也是「装了没生效」最常见的坑。
	if err := os.MkdirAll(m.root, 0o755); err != nil {
		return nil, fmt.Errorf("无法创建插件目录 %s: %w", m.root, err)
	}
	des, err := os.ReadDir(m.root)
	if err != nil {
		return nil, fmt.Errorf("无法读取插件目录 %s: %w", m.root, err)
	}
	out := make(map[string]*entry, len(des))
	for _, de := range des {
		if !de.IsDir() || strings.HasPrefix(de.Name(), ".") {
			continue // 暂存目录、隐藏目录都不是插件
		}
		if e, ok := m.loadEntry(de.Name(), cfgs); ok {
			out[e.id] = e
		}
	}
	return out, nil
}

// loadEntry 读一个目录的清单，不是插件目录返回 false。
func (m *Manager) loadEntry(id string, cfgs map[string]store.PluginConfig) (*entry, bool) {
	dir := filepath.Join(m.root, id)
	cfg, hasCfg := cfgs[id]
	e := &entry{
		id:      id,
		dir:     dir,
		enabled: !cfg.Disabled || !hasCfg,
		values:  copyMap(cfg.Values),
		state:   &hostState{},
	}
	mf, err := LoadManifest(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, false
	case err != nil:
		e.loadErr = err.Error()
		e.descErr = e.loadErr
	case mf.ID != id:
		e.manifest = mf
		e.loadErr = fmt.Sprintf("清单 id 是 %s，与目录名 %s 不一致", mf.ID, id)
		e.descErr = e.loadErr
	default:
		e.manifest = mf
		e.name = mf.Name
		e.version = mf.Version
		e.capable = mf.Capabilities
		switch {
		case mf.Kind == KindContainer:
			// 容器只读清单，没有进程可探，装入即算加载。
			e.loaded = true
		case mf.UI.Mode == ModeCustom:
			e.loadErr = "ui.mode=custom 本期不加载"
			e.descErr = e.loadErr
		}
	}
	if e.enabled && e.loadErr != "" {
		// 停用的插件不报错，只有启用着却起不来才是问题。
		e.loaded = false
	}
	return e, true
}

func (m *Manager) describeAll(ctx context.Context, items map[string]*entry, limit time.Duration) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, describeParallel)
	for _, e := range items {
		if !e.needsDescribe() {
			continue
		}
		wg.Add(1)
		go func(e *entry) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			m.describe(ctx, e, limit)
		}(e)
	}
	wg.Wait()
}

// describe 起一次进程发 describe，拿到展示名、版本与能力清单。
func (m *Manager) describe(ctx context.Context, e *entry, limit time.Duration) {
	e.mu.Lock()
	mf := e.manifest
	values := copyMap(e.values)
	dir := e.dir
	enabled := e.enabled
	e.mu.Unlock()
	if mf == nil || !enabled || mf.Entry == "" {
		return
	}
	timeout := mf.Timeout()
	if timeout > limit {
		timeout = limit
	}
	r := &Runner{Dir: dir, Entry: mf.Entry, Args: mf.Args, Timeout: timeout, Env: ConfigEnv(mf.Config, values)}
	resp, stderr, err := r.Call(ctx, Request{Op: "describe"}, m.hostFor(e))

	e.mu.Lock()
	defer e.mu.Unlock()
	e.checkedAt = m.now()
	if err != nil {
		e.loaded = false
		e.descErr = err.Error()
		if s := firstLine(stderr); s != "" {
			e.descErr += " · " + s
		}
		return
	}
	if !resp.OK {
		e.loaded = false
		e.descErr = strings.TrimSpace(resp.Error)
		if e.descErr == "" {
			e.descErr = "describe 返回失败"
		}
		if resp.Offline {
			e.offlineUntil = m.now().Add(offlineCooldown)
			e.offlineMsg = e.descErr
		}
		return
	}
	e.loaded = true
	e.descErr = ""
	if s := strings.TrimSpace(resp.Name); s != "" {
		e.name = s
	}
	if s := strings.TrimSpace(resp.Version); s != "" {
		e.version = s
	}
	if caps := normalizeCaps(resp.Capabilities); len(caps) > 0 {
		e.capable = caps
	}
}

// reloadOne 只重建一个插件：启停、改参数、装完之后用。
func (m *Manager) reloadOne(ctx context.Context, id string) {
	cfgs := m.configMap()
	e, ok := m.loadEntry(id, cfgs)
	if !ok {
		m.mu.Lock()
		delete(m.items, id)
		m.applied = fingerprint(cfgs)
		m.mu.Unlock()
		return
	}
	m.mu.Lock()
	if old, exists := m.items[id]; exists {
		e.state = old.state
		// 启停/改参数不该抹掉“最近探测”时间，否则界面会跳回零值。
		e.checkedAt = old.checkedAt
	}
	m.items[id] = e
	m.applied = fingerprint(cfgs)
	m.mu.Unlock()
	if e.needsDescribe() {
		m.describe(ctx, e, reloadCap)
	}
}

// hostFor 为一次调用准备宿主回调。
func (m *Manager) hostFor(e *entry) *Host {
	e.mu.Lock()
	var fields []Field
	if e.manifest != nil {
		fields = append([]Field(nil), e.manifest.Config...)
	}
	values := copyMap(e.values)
	state := e.state
	id := e.id
	e.mu.Unlock()
	return newHost(HostOptions{
		ID:     id,
		Fields: fields,
		Values: values,
		State:  state,
		Now:    m.now,
		Logf: func(level, msg string) {
			log.Printf("[插件 %s][%s] %s", id, level, msg)
		},
	})
}

// info 组装对外的描述，凭据类参数只给末四位。
func (e *entry) info(now time.Time) Info {
	e.mu.Lock()
	defer e.mu.Unlock()

	info := Info{
		ID:         e.id,
		Name:       e.name,
		Version:    e.version,
		Kind:       KindSource,
		Container:  DefaultContainer,
		UIMode:     ModeDeclarative,
		UILayout:   DefaultLayout,
		Enabled:    e.enabled,
		Loaded:     e.loaded,
		Capable:    append([]string{}, e.capable...),
		Error:      e.descErr,
		Dir:        e.dir,
		TimeoutSec: int(defaultTimeout / time.Second),
		CheckedAt:  e.checkedAt,
		Fields:     []FieldInfo{},
	}
	if e.name == "" {
		info.Name = e.id
	}
	if e.manifest != nil {
		mf := e.manifest
		info.Description = mf.Description
		info.Kind = mf.Kind
		info.Container = mf.Container
		info.UIMode = mf.UI.Mode
		info.UILayout = mf.UI.Layout
		info.Entry = mf.Entry
		info.TimeoutSec = mf.TimeoutSec
		if info.Name == "" || info.Name == e.id && mf.Name != "" {
			info.Name = mf.Name
		}
		if info.Version == "" {
			info.Version = mf.Version
		}
		info.Fields = make([]FieldInfo, 0, len(mf.Config))
		for _, f := range mf.Config {
			v := e.values[f.Key]
			if f.Credential() {
				v = MaskSecret(v)
			}
			info.Fields = append(info.Fields, FieldInfo{Field: f, Value: v})
		}
	}
	if e.loadErr != "" && info.Error == "" {
		info.Error = e.loadErr
	}
	if !e.offlineUntil.IsZero() && now.Before(e.offlineUntil) {
		info.Offline = true
		info.OfflineMsg = e.offlineMsg
	}
	if e.state != nil {
		e.state.mu.Lock()
		if len(e.state.notices) > 0 {
			info.Notices = append([]Notice(nil), e.state.notices...)
		}
		if !e.state.progress.At.IsZero() {
			p := e.state.progress
			info.Progress = &p
		}
		e.state.mu.Unlock()
	}
	return info
}

// opAllowed 判断插件声明的能力能否放行这个操作。
// 没声明任何能力的老插件按「至少支持检索」处理，其余动作由插件自己报不支持。
func opAllowed(op string, capable []string) bool {
	if op == "describe" {
		return true
	}
	for _, c := range capable {
		if c == op {
			return true
		}
	}
	if len(capable) == 0 && op == "search" {
		return true
	}
	return false
}

func rawString(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return strings.TrimSpace(s)
}

func rawInt(raw json.RawMessage) int {
	var n int
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0
	}
	return n
}

func copyMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// fingerprint 是插件配置的稳定指纹，用来判断配置改动是否需要重建。
func fingerprint(cfgs map[string]store.PluginConfig) string {
	ids := make([]string, 0, len(cfgs))
	for id := range cfgs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var b strings.Builder
	for _, id := range ids {
		c := cfgs[id]
		fmt.Fprintf(&b, "%s|%t|", id, c.Disabled)
		keys := make([]string, 0, len(c.Values))
		for k := range c.Values {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "%s=%s;", k, c.Values[k])
		}
		b.WriteByte('\n')
	}
	return b.String()
}
