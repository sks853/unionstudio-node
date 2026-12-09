// Package journal 把完整的请求与响应落到按天滚动的 JSONL 文件。
//
// 开关关闭时 Record 立即返回（一次原子读 + 返回），不采集正文，
// 也不会产生任何磁盘 IO；开启时才按 max_body_bytes 截断记录。
package journal

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// Entry 是一条请求日志。
type Entry struct {
	At         time.Time `json:"at"`
	Model      string    `json:"model"`
	Upstream   string    `json:"upstream"`
	Method     string    `json:"method"`
	Path       string    `json:"path"`
	Status     int       `json:"status"`
	QueueMS    int64     `json:"queue_ms"`
	TTFTms     int64     `json:"ttft_ms"`
	DurationMS int64     `json:"duration_ms"`
	Bytes      int64     `json:"bytes"`
	Stream     bool      `json:"stream"`
	Client     string    `json:"client,omitempty"`
	Error      string    `json:"error,omitempty"`
	ReqBody    string    `json:"req_body,omitempty"`
	RespBody   string    `json:"resp_body,omitempty"`
	// ReqTruncated 表示请求正文只保留了头部窗口。
	ReqTruncated bool `json:"req_truncated,omitempty"`
	// RespTruncated 表示响应正文只保留了尾部窗口（超时、断流的信息通常在尾部）。
	RespTruncated bool `json:"resp_truncated,omitempty"`
	// ClientAbort 表示客户端中途断开，响应没有写完。
	ClientAbort bool `json:"client_abort,omitempty"`
}

// Stats 是给状态页用的日志运行态。
type Stats struct {
	Enabled      bool   `json:"enabled"`
	Dir          string `json:"dir"`
	File         string `json:"file"`
	MaxBodyBytes int    `json:"max_body_bytes"`
	KeepDays     int    `json:"keep_days"`
	Written      int64  `json:"written"`
	Dropped      int64  `json:"dropped"`
	Bytes        int64  `json:"bytes"`
}

// Journal 是异步写盘的日志器。
type Journal struct {
	enabled   atomic.Bool
	closed    atomic.Bool
	closeOnce sync.Once
	maxBody   atomic.Int64
	keepDay   atomic.Int64

	mu  sync.Mutex
	dir string
	f   *os.File
	day string

	ch      chan Entry
	wg      sync.WaitGroup
	sendMu  sync.RWMutex // 保护「检查 closed 后投递」与 Close 的互斥
	written atomic.Int64
	dropped atomic.Int64
	bytes   atomic.Int64
}

const queueCap = 2048

// Open 创建日志器。enabled 为 false 时不会创建目录，也不会产生任何 IO。
func Open(dir string, maxBody, keepDays int, enabled bool) (*Journal, error) {
	if dir == "" {
		dir = "logs"
	}
	j := &Journal{
		dir: dir,
		ch:  make(chan Entry, queueCap),
	}
	j.maxBody.Store(int64(maxBody))
	j.keepDay.Store(int64(keepDays))
	j.wg.Add(1)
	go j.loop()
	if enabled {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			j.Close() // 停掉写盘协程，避免打开失败时留下悬挂 goroutine
			return nil, err
		}
		if err := j.ensureFile(time.Now()); err != nil {
			j.Close()
			return nil, err
		}
	}
	j.enabled.Store(enabled)
	return j, nil
}

// Configure 热更新日志参数。
func (j *Journal) Configure(enabled bool, dir string, maxBody, keepDays int) {
	if j == nil || j.closed.Load() {
		return
	}
	// maxBody 为 0 表示不截断，需要原样存下来，不能当作「没配」跳过。
	j.maxBody.Store(int64(maxBody))
	j.keepDay.Store(int64(keepDays))
	if dir == "" {
		dir = "logs"
	}

	j.mu.Lock()
	changed := dir != j.dir
	if changed {
		j.closeFileLocked()
		j.dir = dir
	}
	if !enabled {
		// 关闭时立刻释放文件句柄，避免日志目录被长期占用。
		j.closeFileLocked()
	}
	j.mu.Unlock()

	if enabled && (changed || !j.enabled.Load()) {
		if err := os.MkdirAll(dir, 0o755); err == nil {
			_ = j.ensureFile(time.Now())
		} else {
			log.Printf("[日志] 目录不可用 %s: %v", dir, err)
			j.enabled.Store(false)
			return
		}
	}
	j.enabled.Store(enabled)
}

// Enabled 报告当前是否记录日志。
func (j *Journal) Enabled() bool { return j != nil && j.enabled.Load() }

// MaxBody 返回单条正文截断阈值。
func (j *Journal) MaxBody() int {
	if j == nil {
		return 0
	}
	return int(j.maxBody.Load())
}

// Record 提交一条日志，永不阻塞请求路径。
// 关闭后（包括重启时提前 Close）直接丢弃，不会向已关闭的通道写入。
// sendMu 保证「检查 closed」与「投递」之间不会被 Close 插进来。
func (j *Journal) Record(e Entry) {
	if j == nil || !j.enabled.Load() {
		return
	}
	j.sendMu.RLock()
	defer j.sendMu.RUnlock()
	if j.closed.Load() {
		return
	}
	select {
	case j.ch <- e:
	default:
		j.dropped.Add(1)
	}
}

// Stats 返回运行态快照。
func (j *Journal) Stats() Stats {
	if j == nil {
		return Stats{}
	}
	j.mu.Lock()
	file := ""
	if j.f != nil {
		file = j.f.Name()
	}
	dir := j.dir
	j.mu.Unlock()
	return Stats{
		Enabled:      j.enabled.Load(),
		Dir:          dir,
		File:         file,
		MaxBodyBytes: int(j.maxBody.Load()),
		KeepDays:     int(j.keepDay.Load()),
		Written:      j.written.Load(),
		Dropped:      j.dropped.Load(),
		Bytes:        j.bytes.Load(),
	}
}

// Close 停止写入并刷完缓冲区。可以安全地重复调用。
func (j *Journal) Close() {
	if j == nil {
		return
	}
	j.closeOnce.Do(func() {
		j.sendMu.Lock()
		defer j.sendMu.Unlock()
		j.closed.Store(true)
		close(j.ch)
		j.wg.Wait()
		j.mu.Lock()
		j.closeFileLocked()
		j.mu.Unlock()
	})
}

func (j *Journal) loop() {
	defer j.wg.Done()
	for e := range j.ch {
		// 按「写入时刻」选文件，而不是按请求开始时刻：跨零点还在跑的长请求
		// 不能让进程在昨天的文件和今天的文件之间来回切。
		if err := j.ensureFile(time.Now()); err != nil {
			j.dropped.Add(1)
			continue
		}
		raw, err := json.Marshal(e)
		if err != nil {
			j.dropped.Add(1)
			continue
		}
		raw = append(raw, '\n')
		j.mu.Lock()
		if j.f != nil {
			if _, err := j.f.Write(raw); err != nil {
				j.mu.Unlock()
				j.dropped.Add(1)
				continue
			}
			j.bytes.Add(int64(len(raw)))
			j.written.Add(1)
		}
		j.mu.Unlock()
	}
}

func (j *Journal) ensureFile(now time.Time) error {
	day := now.Format("20060102")
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.f != nil && j.day == day {
		return nil
	}
	j.closeFileLocked()
	path := filepath.Join(j.dir, fmt.Sprintf("requests-%s.jsonl", day))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	j.f = f
	j.day = day
	if keep := j.keepDay.Load(); keep > 0 {
		go j.cleanup(int(keep))
	}
	return nil
}

func (j *Journal) closeFileLocked() {
	if j.f != nil {
		_ = j.f.Close()
		j.f = nil
	}
}

// cleanup 删除超过保留天数的日志文件。
func (j *Journal) cleanup(keep int) {
	cutoff := time.Now().AddDate(0, 0, -keep)
	entries, err := os.ReadDir(j.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if len(name) < len("requests-20060102.jsonl") || name[:9] != "requests-" {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(j.dir, name)); err != nil {
			log.Printf("[日志] 清理 %s 失败: %v", name, err)
		}
	}
}
