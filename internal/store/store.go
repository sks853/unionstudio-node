// Package store 负责配置的定义、校验、持久化与热加载。
//
// 设计要点：
//  1. 所有可调参数都固化在同一个 JSON 文件里，任何改动立即落盘；
//  2. 外部改动文件也会被监听并热应用；
//  3. 始终保留上一份合法配置作为缓存，外部改动非法时自动回滚到它。
package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Upstream 是一台上游推理实例，任何提供 OpenAI 兼容接口的服务都可以接入。
type Upstream struct {
	ID               string         `json:"id"`
	Name             string         `json:"name"`
	BaseURL          string         `json:"base_url"`
	APIKey           string         `json:"api_key"`
	Concurrency      int            `json:"concurrency"`                 // 默认并发额度，0 表示不限（不再默认 1）
	ModelConcurrency map[string]int `json:"model_concurrency,omitempty"` // 按模型覆盖额度，0 或未配置表示不限
	DisabledModels   []string       `json:"disabled_models,omitempty"`   // 作者排除的模型：探活后从池里过滤掉
	TimeoutSec       int            `json:"timeout_sec"`                 // 单个请求的读超时，0 表示不限
	Enabled          bool           `json:"enabled"`
}

// ConcurrencyFor 返回某个模型在这台实例上的并发额度，0 表示不限。
// 一台实例可能同时加载多个模型，各自的并行度并不相同，
// 因此额度按 (实例, 模型) 计算，未单独配置时回落到默认值。
func (u *Upstream) ConcurrencyFor(model string) int {
	if u == nil {
		return 0
	}
	if v, ok := u.ModelConcurrency[model]; ok && v > 0 {
		return v
	}
	if u.Concurrency > 0 {
		return u.Concurrency
	}
	return 0
}

// DisabledModel 判断某个模型是否被作者从这台实例上排除。
func (u *Upstream) DisabledModel(model string) bool {
	if u == nil {
		return false
	}
	for _, m := range u.DisabledModels {
		if m == model {
			return true
		}
	}
	return false
}

// LogConfig 控制请求日志的落盘行为。
type LogConfig struct {
	Enabled      bool   `json:"enabled"`        // 关闭时不采集请求/响应正文，几乎零开销
	Dir          string `json:"dir"`            // 日志目录，相对路径按进程工作目录解析
	MaxBodyBytes *int   `json:"max_body_bytes"` // 单条正文上限；nil 表示未配置（按默认值），0 表示不截断
	KeepDays     int    `json:"keep_days"`      // 日志保留天数，0 表示不清理
}

// MaxBody 返回生效的单条正文上限，0 表示不截断。
// 用指针区分「没配」和「配成 0」，否则 0 会被默认值覆盖，无法表达不限。
func (l LogConfig) MaxBody() int {
	if l.MaxBodyBytes == nil {
		return DefaultMaxBodyBytes
	}
	return *l.MaxBodyBytes
}

// intPtr 返回 int 的指针，供构造默认配置使用。
func intPtr(v int) *int { return &v }

// PluginConfig 是一个插件在这台机器上的选择：启用与否、以及清单参数的值。
// 插件本体在 <配置文件所在目录>/plugins/<id>/，这里只存用户在界面上做过的选择，
// 所以换一份插件包升级时参数与停用状态都还在。
type PluginConfig struct {
	ID       string            `json:"id"`
	Disabled bool              `json:"disabled,omitempty"` // 停用只改标志，插件目录与参数都保留
	Values   map[string]string `json:"values,omitempty"`   // 清单声明过的参数值
}

// RecentConfig 控制内存里的「最近请求」环形缓冲。
type RecentConfig struct {
	Enabled bool `json:"enabled"` // 关闭后既不记录也不下发，页面不再渲染该面板
	Limit   int  `json:"limit"`   // 保留条数，0 表示使用默认滚动窗口
}

// Config 是落盘的完整配置。
type Config struct {
	Listen string `json:"listen"`
	// AdminListen 是管理面板与 /api 的地址，和对外服务分开：
	// 停掉对外服务时面板仍然可用。默认本机回环。
	AdminListen      string       `json:"admin_listen"`
	QueueTimeoutSec  int          `json:"queue_timeout_sec"`  // 并发全满时最多排队多久
	ProbeIntervalSec int          `json:"probe_interval_sec"` // 探活间隔
	Log              LogConfig    `json:"log"`
	Recent           RecentConfig `json:"recent"`
	Upstreams        []*Upstream  `json:"upstreams"`
	// Plugins 只记插件在本机的选择，插件本体在 plugins/ 目录里。
	// 目录里没有对应插件的条目会在界面上被标为「目录缺失」，不会被自动删掉。
	Plugins []*PluginConfig `json:"plugins"`
}

// 常量约束，校验与前端提示共用。
const (
	DefaultListen        = "127.0.0.1:8080"
	DefaultAdminListen   = "127.0.0.1:8081"
	DefaultQueueTimeout  = 30
	DefaultProbeInterval = 5
	DefaultMaxBodyBytes  = 64 << 10
	DefaultRecentLimit   = 200
	MaxRecentLimit       = 20000
	MaxBodyBytesLimit    = 16 << 20
)

// Default 返回一份空配置的默认值。
func Default() *Config {
	return &Config{
		Listen:           DefaultListen,
		AdminListen:      DefaultAdminListen,
		QueueTimeoutSec:  DefaultQueueTimeout,
		ProbeIntervalSec: DefaultProbeInterval,
		Upstreams:        []*Upstream{},
		Log: LogConfig{
			Enabled:      false,
			Dir:          "logs",
			MaxBodyBytes: intPtr(DefaultMaxBodyBytes),
			KeepDays:     7,
		},
		Recent: RecentConfig{
			Enabled: true,
			Limit:   0,
		},
	}
}

// ApplyDefaults 补齐缺失字段，让老配置文件能平滑升级。
func ApplyDefaults(c *Config) {
	if c.Listen == "" {
		c.Listen = DefaultListen
	}
	if c.AdminListen == "" {
		c.AdminListen = DefaultAdminListen
	}
	if c.QueueTimeoutSec <= 0 {
		c.QueueTimeoutSec = DefaultQueueTimeout
	}
	if c.ProbeIntervalSec <= 0 {
		c.ProbeIntervalSec = DefaultProbeInterval
	}
	if c.Log.Dir == "" {
		c.Log.Dir = "logs"
	}
	if c.Log.MaxBodyBytes == nil {
		c.Log.MaxBodyBytes = intPtr(DefaultMaxBodyBytes)
	}
	if c.Recent.Limit < 0 {
		c.Recent.Limit = 0
	}
	if c.Upstreams == nil {
		c.Upstreams = []*Upstream{}
	}
	for _, u := range c.Upstreams {
		if u != nil {
			normalizeUpstream(u)
		}
	}
	c.Plugins = normalizePlugins(c.Plugins)
}

// normalizePlugins 丢掉空条目并逐个归一，返回新切片（不与原切片共享底层数组）。
func normalizePlugins(in []*PluginConfig) []*PluginConfig {
	out := make([]*PluginConfig, 0, len(in))
	for _, p := range in {
		if p == nil {
			continue
		}
		cp := *p
		cp.ID = strings.TrimSpace(cp.ID)
		if cp.ID == "" {
			continue
		}
		if cp.Values != nil {
			vs := make(map[string]string, len(cp.Values))
			for k, v := range cp.Values {
				k = strings.TrimSpace(k)
				if k == "" {
					continue
				}
				vs[k] = v
			}
			cp.Values = vs
		}
		out = append(out, &cp)
	}
	return out
}

// Validate 检查整份配置是否合法。
func Validate(c *Config) error {
	if err := validateListen(c.Listen); err != nil {
		return err
	}
	if err := validateAddr("admin_listen", c.AdminListen); err != nil {
		return err
	}
	if c.QueueTimeoutSec < 1 || c.QueueTimeoutSec > 3600 {
		return fmt.Errorf("queue_timeout_sec 必须在 1..3600 之间，当前 %d", c.QueueTimeoutSec)
	}
	if c.ProbeIntervalSec < 1 || c.ProbeIntervalSec > 3600 {
		return fmt.Errorf("probe_interval_sec 必须在 1..3600 之间，当前 %d", c.ProbeIntervalSec)
	}
	if c.Log.Enabled && strings.TrimSpace(c.Log.Dir) == "" {
		return errors.New("开启日志时 log.dir 不能为空")
	}
	if v := c.Log.MaxBody(); v < 0 || v > MaxBodyBytesLimit {
		return fmt.Errorf("log.max_body_bytes 必须在 0..%d 之间（0 表示不截断），当前 %d", MaxBodyBytesLimit, v)
	}
	if c.Log.KeepDays < 0 || c.Log.KeepDays > 3650 {
		return fmt.Errorf("log.keep_days 必须在 0..3650 之间，当前 %d", c.Log.KeepDays)
	}
	if c.Recent.Limit < 0 || c.Recent.Limit > MaxRecentLimit {
		return fmt.Errorf("recent.limit 必须在 0..%d 之间，当前 %d", MaxRecentLimit, c.Recent.Limit)
	}
	seen := map[string]bool{}
	for i, u := range c.Upstreams {
		if u == nil {
			return fmt.Errorf("upstreams[%d] 为空", i)
		}
		if err := validateUpstream(u); err != nil {
			return fmt.Errorf("upstreams[%d]: %w", i, err)
		}
		if seen[u.ID] {
			return fmt.Errorf("上游 id 重复: %s", u.ID)
		}
		seen[u.ID] = true
	}
	// 插件条目的 id 同时是目录名与接口参数，不能为空也不能重复。
	seenPlugin := map[string]bool{}
	for i, p := range c.Plugins {
		if p == nil {
			return fmt.Errorf("plugins[%d] 为空", i)
		}
		if strings.TrimSpace(p.ID) == "" {
			return fmt.Errorf("plugins[%d]: id 不能为空", i)
		}
		if len(p.ID) > 64 {
			return fmt.Errorf("plugins[%d]: id 超过 64 字符", i)
		}
		if seenPlugin[p.ID] {
			return fmt.Errorf("插件 id 重复: %s", p.ID)
		}
		seenPlugin[p.ID] = true
	}
	return nil
}

func validateListen(v string) error {
	return validateAddr("listen", v)
}

// validateAddr 校验 host:port 形式，两个监听字段共用。
func validateAddr(field, v string) error {
	_, port, err := net.SplitHostPort(strings.TrimSpace(v))
	if err != nil {
		return fmt.Errorf("%s 不是合法的 host:port: %q", field, v)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("%s 端口非法: %q", field, port)
	}
	return nil
}

func validateUpstream(u *Upstream) error {
	if strings.TrimSpace(u.ID) == "" {
		return errors.New("id 不能为空")
	}
	if !strings.HasPrefix(u.BaseURL, "http://") && !strings.HasPrefix(u.BaseURL, "https://") {
		return fmt.Errorf("base_url 必须以 http:// 或 https:// 开头: %q", u.BaseURL)
	}
	// 光有前缀不够，"http://" 这种也能过，必须能解析出主机名。
	parsed, err := url.Parse(u.BaseURL)
	if err != nil || parsed.Host == "" {
		return fmt.Errorf("base_url 无法解析: %q", u.BaseURL)
	}
	if u.Concurrency < 0 || u.Concurrency > 64 {
		return fmt.Errorf("并发数必须在 0..64 之间（0 表示不限），当前 %d", u.Concurrency)
	}
	for m, v := range u.ModelConcurrency {
		if strings.TrimSpace(m) == "" {
			return errors.New("model_concurrency 里的模型名不能为空")
		}
		if v < 0 || v > 64 {
			return fmt.Errorf("model_concurrency[%s] 必须在 0..64 之间（0 表示不限），当前 %d", m, v)
		}
	}
	for _, m := range u.DisabledModels {
		if strings.TrimSpace(m) == "" {
			return errors.New("disabled_models 里的模型名不能为空")
		}
	}
	if u.TimeoutSec < 0 || u.TimeoutSec > 3600 {
		return fmt.Errorf("timeout_sec 必须在 0..3600 之间，当前 %d", u.TimeoutSec)
	}
	return nil
}

func normalizeUpstream(u *Upstream) {
	u.ID = strings.TrimSpace(u.ID)
	u.BaseURL = strings.TrimRight(strings.TrimSpace(u.BaseURL), "/")
	u.APIKey = strings.TrimSpace(u.APIKey)
	// 并发 0 是合法值（不限并发），不能兜成 1——兜了就变成硬限流。
	if u.Concurrency < 0 {
		u.Concurrency = 0
	}
	// 深拷贝，避免快照与配置共享同一个 map。
	if u.ModelConcurrency != nil {
		cp := make(map[string]int, len(u.ModelConcurrency))
		for k, v := range u.ModelConcurrency {
			cp[k] = v
		}
		u.ModelConcurrency = cp
	}
	if len(u.DisabledModels) > 0 {
		seen := make(map[string]bool, len(u.DisabledModels))
		out := make([]string, 0, len(u.DisabledModels))
		for _, m := range u.DisabledModels {
			m = strings.TrimSpace(m)
			if m == "" || seen[m] {
				continue
			}
			seen[m] = true
			out = append(out, m)
		}
		sort.Strings(out)
		u.DisabledModels = out
		// 已排除的模型不再保留按模型额度，免得排除后还留着一条看不见的配置。
		for _, m := range out {
			delete(u.ModelConcurrency, m)
		}
	}
	if u.Name == "" {
		u.Name = u.ID
	}
}

// stripBOM 去掉 UTF-8 BOM。Windows 记事本另存的 JSON 会带 BOM，
// 直接 Unmarshal 会报「invalid character 'ï'」，看起来像配置坏了。
func stripBOM(raw []byte) []byte {
	return bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
}

// Store 持有内存中的配置，并在改动后落盘。
type Store struct {
	mu        sync.RWMutex
	path      string
	cfg       *Config
	lastValid *Config  // 配置缓存：上一份通过校验的配置
	fileHash  [32]byte // 最近一次读写的内容指纹，用来识别自身写入与外部改动
	lastErr   string
	lastErrAt time.Time

	listeners []func(*Config, error)
}

// Load 读取配置；文件不存在时写入一份默认配置。
func Load(path string) (*Store, error) {
	s := &Store{path: path, cfg: Default(), lastValid: Default()}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := s.saveLocked(); err != nil {
			return nil, err
		}
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	cfg := Default()
	if err := json.Unmarshal(stripBOM(raw), cfg); err != nil {
		return nil, fmt.Errorf("配置解析失败: %w", err)
	}
	ApplyDefaults(cfg)
	if err := Validate(cfg); err != nil {
		return nil, fmt.Errorf("配置校验失败: %w", err)
	}
	s.cfg = cfg
	s.lastValid = clone(cfg)
	s.fileHash = sha256.Sum256(raw)
	return s, nil
}

// Path 返回配置文件路径。
func (s *Store) Path() string { return s.path }

// Snapshot 返回配置的深拷贝，供只读使用。
func (s *Store) Snapshot() *Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return clone(s.cfg)
}

// Upstreams 返回上游列表的拷贝。
func (s *Store) Upstreams() []*Upstream { return s.Snapshot().Upstreams }

// Get 按 id 查找上游，返回深拷贝（含 model_concurrency 的独立副本），调用方可以随意改。
func (s *Store) Get(id string) (*Upstream, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, u := range s.cfg.Upstreams {
		if u.ID == id {
			return cloneUpstream(u), true
		}
	}
	return nil, false
}

// LastError 返回最近一次被拒绝的外部改动。
func (s *Store) LastError() (string, time.Time) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastErr, s.lastErrAt
}

// OnChange 注册配置变更回调，会在热加载成功或回滚后触发。
func (s *Store) OnChange(fn func(*Config, error)) {
	s.mu.Lock()
	s.listeners = append(s.listeners, fn)
	s.mu.Unlock()
}

// Put 新增或按 id 覆盖一个上游，并落盘。
func (s *Store) Put(u *Upstream) error {
	cp := cloneUpstream(u)
	normalizeUpstream(cp)
	if err := validateUpstream(cp); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := clone(s.cfg)
	for i, old := range s.cfg.Upstreams {
		if old.ID == cp.ID {
			s.cfg.Upstreams[i] = cp
			return s.saveOrRestore(prev)
		}
	}
	s.cfg.Upstreams = append(s.cfg.Upstreams, cp)
	return s.saveOrRestore(prev)
}

// Delete 按 id 删除上游，并落盘。
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// 先留一份原样，再新建切片；直接就地过滤会改掉备份所指向的底层数组。
	prev := clone(s.cfg)
	out := make([]*Upstream, 0, len(s.cfg.Upstreams))
	found := false
	for _, u := range s.cfg.Upstreams {
		if u.ID == id {
			found = true
			continue
		}
		out = append(out, u)
	}
	if !found {
		return fmt.Errorf("上游不存在: %s", id)
	}
	s.cfg.Upstreams = out
	return s.saveOrRestore(prev)
}

// PluginConfigs 返回插件配置的深拷贝，调用方可以随意改。
func (s *Store) PluginConfigs() []*PluginConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return clonePlugins(s.cfg.Plugins)
}

// PluginConfig 按 id 取一个插件配置；没有返回空值与 false。
func (s *Store) PluginConfig(id string) (PluginConfig, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, p := range s.cfg.Plugins {
		if p.ID == id {
			return *clonePlugin(p), true
		}
	}
	return PluginConfig{}, false
}

// PutPlugin 新增或按 id 覆盖一个插件配置，并落盘。
func (s *Store) PutPlugin(p PluginConfig) error {
	cp := clonePlugin(&p)
	cp.ID = strings.TrimSpace(cp.ID)
	if cp.ID == "" {
		return errors.New("插件 id 不能为空")
	}
	if len(cp.ID) > 64 {
		return fmt.Errorf("插件 id 超过 64 字符: %s", cp.ID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := clone(s.cfg)
	for i, old := range s.cfg.Plugins {
		if old.ID == cp.ID {
			s.cfg.Plugins[i] = cp
			return s.saveOrRestore(prev)
		}
	}
	s.cfg.Plugins = append(s.cfg.Plugins, cp)
	return s.saveOrRestore(prev)
}

// DeletePlugin 按 id 摘掉插件配置，并落盘。
// 只动配置，不碰插件目录——目录的删除由插件管理器负责。
func (s *Store) DeletePlugin(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := clone(s.cfg)
	out := make([]*PluginConfig, 0, len(s.cfg.Plugins))
	found := false
	for _, p := range s.cfg.Plugins {
		if p.ID == id {
			found = true
			continue
		}
		out = append(out, p)
	}
	if !found {
		return fmt.Errorf("插件配置不存在: %s", id)
	}
	s.cfg.Plugins = out
	return s.saveOrRestore(prev)
}

// Replace 用一份新配置整体替换当前配置，校验通过后落盘。
func (s *Store) Replace(cfg *Config) error {
	next := clone(cfg)
	ApplyDefaults(next)
	if err := Validate(next); err != nil {
		return err
	}
	s.mu.Lock()
	prev := clone(s.cfg)
	s.cfg = next
	err := s.saveOrRestore(prev)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	s.fire(next)
	return nil
}

// saveOrRestore 落盘失败时把内存配置退回改动前，避免「内存说改了、文件没改」。
func (s *Store) saveOrRestore(prev *Config) error {
	if err := s.saveLocked(); err != nil {
		s.cfg = prev
		return err
	}
	return nil
}

// fire 通知所有监听者，回调在锁外执行。
func (s *Store) fire(c *Config) {
	s.mu.RLock()
	ls := append([]func(*Config, error){}, s.listeners...)
	s.mu.RUnlock()
	for _, fn := range ls {
		fn(clone(c), nil)
	}
}

func (s *Store) saveLocked() error {
	raw, err := json.MarshalIndent(s.cfg, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if dir := filepath.Dir(s.path); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := replaceFile(tmp, s.path); err != nil {
		_ = os.Remove(tmp) // 别把半成品留在目录里
		return err
	}
	s.fileHash = sha256.Sum256(raw)
	s.lastValid = clone(s.cfg)
	// 自己成功写盘后，之前的非法改动告警就算处理完了。
	s.lastErr = ""
	s.lastErrAt = time.Time{}
	return nil
}

// Watch 开始监听配置文件的外部改动。interval 为轮询间隔。
func (s *Store) Watch(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Second
	}
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.reloadIfChanged()
			}
		}
	}()
}

func (s *Store) reloadIfChanged() {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.reject(errors.New("配置文件被删除"))
		}
		return
	}
	h := sha256.Sum256(raw)
	s.mu.RLock()
	same := h == s.fileHash
	s.mu.RUnlock()
	if same {
		return
	}

	next := Default()
	if err := json.Unmarshal(stripBOM(raw), next); err != nil {
		s.reject(fmt.Errorf("配置语法错误: %w", err))
		return
	}
	ApplyDefaults(next)
	if err := Validate(next); err != nil {
		s.reject(err)
		return
	}

	s.mu.Lock()
	s.cfg = next
	s.lastValid = clone(next)
	s.fileHash = h
	s.lastErr = ""
	s.lastErrAt = time.Time{}
	listeners := append([]func(*Config, error){}, s.listeners...)
	s.mu.Unlock()

	log.Printf("[配置] 外部改动已生效")
	for _, fn := range listeners {
		fn(clone(next), nil)
	}
}

// reject 丢弃非法的外部改动，并把文件写回上一份合法配置。
func (s *Store) reject(cause error) {
	s.mu.Lock()
	// 同样的错误反复出现（例如文件一直被写坏、又写不回去）就只记一次，
	// 否则每秒一条日志会把日志文件刷满。
	repeated := s.lastErr == cause.Error()
	restore := clone(s.lastValid)
	raw, err := json.MarshalIndent(restore, "", "  ")
	if err != nil {
		s.mu.Unlock()
		return
	}
	raw = append(raw, '\n')
	s.cfg = restore
	s.fileHash = sha256.Sum256(raw)
	s.lastErr = cause.Error()
	s.lastErrAt = time.Now()
	listeners := append([]func(*Config, error){}, s.listeners...)
	s.mu.Unlock()

	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		if !repeated {
			log.Printf("[配置] 非法改动已拒绝（%v），但回写失败: %v", cause, err)
		}
		return
	}
	if err := replaceFile(tmp, s.path); err != nil {
		if !repeated {
			log.Printf("[配置] 非法改动已拒绝（%v），但回写失败: %v", cause, err)
		}
		return
	}
	if !repeated {
		log.Printf("[配置] 非法改动已拒绝（%v），已回滚到上一份合法配置", cause)
	}
	for _, fn := range listeners {
		fn(clone(restore), cause)
	}
}

// replaceFile 原子替换目标文件。
// Windows 上 os.Rename 覆盖已存在文件时，若杀毒软件或索引服务短暂持有目标
// 文件句柄，会返回 "Access is denied"，因此这里退避重试若干次。
func replaceFile(tmp, dst string) error {
	var err error
	for i := 0; i < 10; i++ {
		if err = os.Rename(tmp, dst); err == nil {
			return nil
		}
		time.Sleep(time.Duration(20*(i+1)) * time.Millisecond)
	}
	return err
}

func clone(c *Config) *Config {
	if c == nil {
		return Default()
	}
	out := *c
	if c.Log.MaxBodyBytes != nil {
		out.Log.MaxBodyBytes = intPtr(*c.Log.MaxBodyBytes)
	}
	out.Upstreams = make([]*Upstream, 0, len(c.Upstreams))
	for _, u := range c.Upstreams {
		if u == nil {
			continue
		}
		out.Upstreams = append(out.Upstreams, cloneUpstream(u))
	}
	out.Plugins = clonePlugins(c.Plugins)
	return &out
}

// clonePlugins 深拷贝插件配置切片，values 不与原对象共享。
func clonePlugins(in []*PluginConfig) []*PluginConfig {
	out := make([]*PluginConfig, 0, len(in))
	for _, p := range in {
		if p == nil {
			continue
		}
		out = append(out, clonePlugin(p))
	}
	return out
}

func clonePlugin(p *PluginConfig) *PluginConfig {
	if p == nil {
		return nil
	}
	cp := *p
	if p.Values != nil {
		vs := make(map[string]string, len(p.Values))
		for k, v := range p.Values {
			vs[k] = v
		}
		cp.Values = vs
	}
	return &cp
}

// cloneUpstream 深拷贝一个上游，model_concurrency 不与原对象共享。
func cloneUpstream(u *Upstream) *Upstream {
	if u == nil {
		return nil
	}
	cp := *u
	if u.ModelConcurrency != nil {
		ms := make(map[string]int, len(u.ModelConcurrency))
		for k, v := range u.ModelConcurrency {
			ms[k] = v
		}
		cp.ModelConcurrency = ms
	}
	if u.DisabledModels != nil {
		cp.DisabledModels = append([]string{}, u.DisabledModels...)
	}
	return &cp
}
