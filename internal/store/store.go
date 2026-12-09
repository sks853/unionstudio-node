// Package store 负责上游注册表的定义与持久化。
// 配置以单个 JSON 文件保存，写入采用临时文件 + 重命名，避免半截文件。
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type Upstream struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	BaseURL    string `json:"base_url"`
	APIKey     string `json:"api_key"`
	TimeoutSec int    `json:"timeout_sec"` // 单个请求的读超时，0 表示不限
	Enabled    bool   `json:"enabled"`
}

// Config 是落盘的完整配置。
type Config struct {
	Listen           string      `json:"listen"`
	QueueTimeoutSec  int         `json:"queue_timeout_sec"`  // 槽位全满时最多排队多久
	ProbeIntervalSec int         `json:"probe_interval_sec"` // 探活间隔
	Upstreams        []*Upstream `json:"upstreams"`
}

// Default 返回一份空配置的默认值。
func Default() *Config {
	return &Config{
		Listen:           "127.0.0.1:8080",
		QueueTimeoutSec:  30,
		ProbeIntervalSec: 5,
		Upstreams:        []*Upstream{},
	}
}

// Store 持有内存中的配置，并在改动后落盘。
type Store struct {
	mu   sync.RWMutex
	path string
	cfg  *Config
}

// Load 读取配置；文件不存在时返回默认配置（不落盘）。
func Load(path string) (*Store, error) {
	s := &Store{path: path, cfg: Default()}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	cfg := Default()
	if err := json.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("配置解析失败: %w", err)
	}
	s.cfg = cfg
	return s, nil
}

// Path 返回配置文件路径。
func (s *Store) Path() string { return s.path }

// Snapshot 返回配置的深拷贝，供只读使用。
func (s *Store) Snapshot() *Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := *s.cfg
	out.Upstreams = make([]*Upstream, 0, len(s.cfg.Upstreams))
	for _, u := range s.cfg.Upstreams {
		cp := *u
		out.Upstreams = append(out.Upstreams, &cp)
	}
	return &out
}

// Upstreams 返回上游列表的拷贝。
func (s *Store) Upstreams() []*Upstream { return s.Snapshot().Upstreams }

// Get 按 id 查找上游。
func (s *Store) Get(id string) (*Upstream, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, u := range s.cfg.Upstreams {
		if u.ID == id {
			cp := *u
			return &cp, true
		}
	}
	return nil, false
}

// Put 新增或按 id 覆盖一个上游，并落盘。
func (s *Store) Put(u *Upstream) error {
	if err := normalize(u); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, old := range s.cfg.Upstreams {
		if old.ID == u.ID {
			cp := *u
			s.cfg.Upstreams[i] = &cp
			return s.saveLocked()
		}
	}
	cp := *u
	s.cfg.Upstreams = append(s.cfg.Upstreams, &cp)
	return s.saveLocked()
}

// Delete 按 id 删除上游，并落盘。
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.cfg.Upstreams[:0]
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
	return s.saveLocked()
}

// SetRuntime 更新运行期参数（监听地址、排队与探活间隔）并落盘。
func (s *Store) SetRuntime(listen string, queueTimeout, probeInterval int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if listen != "" {
		s.cfg.Listen = listen
	}
	if queueTimeout > 0 {
		s.cfg.QueueTimeoutSec = queueTimeout
	}
	if probeInterval > 0 {
		s.cfg.ProbeIntervalSec = probeInterval
	}
	return s.saveLocked()
}

func (s *Store) saveLocked() error {
	raw, err := json.MarshalIndent(s.cfg, "", "  ")
	if err != nil {
		return err
	}
	if dir := filepath.Dir(s.path); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func normalize(u *Upstream) error {
	u.ID = strings.TrimSpace(u.ID)
	if u.ID == "" {
		return errors.New("id 不能为空")
	}
	u.BaseURL = strings.TrimRight(strings.TrimSpace(u.BaseURL), "/")
	if u.BaseURL == "" {
		return errors.New("base_url 不能为空")
	}
	if !strings.HasPrefix(u.BaseURL, "http://") && !strings.HasPrefix(u.BaseURL, "https://") {
		return errors.New("base_url 必须以 http:// 或 https:// 开头")
	}
	if u.Slots < 1 {
		u.Slots = 1
	}
	if u.Name == "" {
		u.Name = u.ID
	}
	return nil
}
