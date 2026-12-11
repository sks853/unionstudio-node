package plugin

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// 宿主侧的配额与保留量。
const (
	// notifyPerMinute 是 notify 的每分钟上限，超限回 RATE_LIMITED。
	notifyPerMinute = 10
	// notifyKeep 是内存里保留的最近通知条数，供面板展示。
	notifyKeep = 20
)

// Notice 是一条插件通过宿主发出来的通知。
type Notice struct {
	Level string    `json:"level"`
	Text  string    `json:"text"`
	At    time.Time `json:"at"`
}

// Progress 是插件最近一次上报的进度，只做展示，不参与调度。
type Progress struct {
	Phase string    `json:"phase"`
	Done  int64     `json:"done"`
	Total int64     `json:"total"`
	At    time.Time `json:"at"`
}

// hostState 是跨调用保留的插件状态：通知、进度与限流窗口。
// 一次调用一个进程，但这些状态属于「这个插件」而不是某一次调用。
type hostState struct {
	mu       sync.Mutex
	notices  []Notice
	progress Progress
	sends    []time.Time
}

// Host 在单次调用里回应插件的宿主调用。
//
// 只实现协议白名单里 US 真正能兑现的方法：下载队列尚未接入，
// download.* 一律回 UNSUPPORTED，而不是假装成功。
type Host struct {
	id     string
	fields []Field
	values map[string]string
	state  *hostState
	now    func() time.Time
	logf   func(level, msg string)
}

// HostOptions 是一次调用需要的宿主上下文。
type HostOptions struct {
	ID     string
	Fields []Field
	Values map[string]string
	State  *hostState
	Now    func() time.Time
	Logf   func(level, msg string)
}

func newHost(o HostOptions) *Host {
	h := &Host{
		id:     o.ID,
		fields: o.Fields,
		values: o.Values,
		state:  o.State,
		now:    o.Now,
		logf:   o.Logf,
	}
	if h.state == nil {
		h.state = &hostState{}
	}
	if h.now == nil {
		h.now = time.Now
	}
	if h.logf == nil {
		h.logf = func(string, string) {}
	}
	return h
}

// 宿主方法白名单。不在表里的一律 UNSUPPORTED，不能当成参数错误。
var hostMethods = map[string]bool{
	"download.enqueue": true,
	"download.status":  true,
	"download.list":    true,
	"download.cancel":  true,
	"log.write":        true,
	"notify":           true,
	"progress.report":  true,
	"config.get":       true,
	"secret.get":       true,
}

// 本机没有下载队列，这几个方法属于「白名单里但本期兑现不了」。
var hostUnwired = map[string]bool{
	"download.enqueue": true,
	"download.status":  true,
	"download.list":    true,
	"download.cancel":  true,
}

// Handle 处理一条宿主调用帧，返回要写回 stdin 的回复。
func (h *Host) Handle(f HostFrame) HostReply {
	method := strings.TrimSpace(f.Host)
	id := f.ID
	if !hostMethods[method] {
		return hostErr(id, CodeUnsupported, "宿主不认识这个方法: "+method)
	}
	if hostUnwired[method] {
		return hostErr(id, CodeUnsupported, "US 本期没有下载队列，"+method+" 暂不可用")
	}
	switch method {
	case "log.write":
		return h.logWrite(id, f.Params)
	case "notify":
		return h.notify(id, f.Params)
	case "progress.report":
		return h.progressReport(id, f.Params)
	case "config.get":
		return hostOK(id, h.declaredValues())
	case "secret.get":
		return h.secretGet(id, f.Params)
	}
	return hostErr(id, CodeUnsupported, "宿主不认识这个方法: "+method)
}

func (h *Host) logWrite(id string, raw json.RawMessage) HostReply {
	var p struct {
		Level  string         `json:"level"`
		Msg    string         `json:"msg"`
		Fields map[string]any `json:"fields"`
	}
	if err := decodeParams(raw, &p); err != nil {
		return hostErr(id, CodeBadParams, err.Error())
	}
	if strings.TrimSpace(p.Msg) == "" {
		return hostErr(id, CodeBadParams, "msg 必填")
	}
	level := normalizeLevel(p.Level)
	var extra string
	if len(p.Fields) > 0 {
		keys := make([]string, 0, len(p.Fields))
		for k := range p.Fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var b strings.Builder
		for _, k := range keys {
			v := fmt.Sprint(maskFieldValue(k, p.Fields[k]))
			fmt.Fprintf(&b, " %s=%s", k, v)
		}
		extra = b.String()
	}
	h.logf(level, p.Msg+extra)
	return hostOK(id, struct{}{})
}

func (h *Host) notify(id string, raw json.RawMessage) HostReply {
	var p struct {
		Level string `json:"level"`
		Text  string `json:"text"`
	}
	if err := decodeParams(raw, &p); err != nil {
		return hostErr(id, CodeBadParams, err.Error())
	}
	text := strings.TrimSpace(p.Text)
	if text == "" {
		return hostErr(id, CodeBadParams, "text 必填")
	}
	now := h.now()
	h.state.mu.Lock()
	// 滑窗：只保留一分钟内的发送记录，超限时给出还需等待的秒数。
	cut := now.Add(-time.Minute)
	kept := h.state.sends[:0]
	for _, t := range h.state.sends {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	h.state.sends = kept
	if len(h.state.sends) >= notifyPerMinute {
		wait := int(h.state.sends[0].Add(time.Minute).Sub(now).Seconds()) + 1
		h.state.mu.Unlock()
		if wait < 1 {
			wait = 1
		}
		return rateLimited(id, wait)
	}
	h.state.sends = append(h.state.sends, now)
	h.state.notices = append(h.state.notices, Notice{Level: normalizeLevel(p.Level), Text: text, At: now})
	if len(h.state.notices) > notifyKeep {
		h.state.notices = append([]Notice(nil), h.state.notices[len(h.state.notices)-notifyKeep:]...)
	}
	h.state.mu.Unlock()

	h.logf(normalizeLevel(p.Level), text)
	return hostOK(id, struct{}{})
}

func (h *Host) progressReport(id string, raw json.RawMessage) HostReply {
	var p struct {
		Phase string `json:"phase"`
		Done  int64  `json:"done"`
		Total int64  `json:"total"`
	}
	if err := decodeParams(raw, &p); err != nil {
		return hostErr(id, CodeBadParams, err.Error())
	}
	phase := strings.TrimSpace(p.Phase)
	if phase == "" {
		phase = "working"
	}
	h.state.mu.Lock()
	h.state.progress = Progress{Phase: phase, Done: p.Done, Total: p.Total, At: h.now()}
	h.state.mu.Unlock()
	return hostOK(id, struct{}{})
}

func (h *Host) secretGet(id string, raw json.RawMessage) HostReply {
	var p struct {
		Key string `json:"key"`
	}
	if err := decodeParams(raw, &p); err != nil {
		return hostErr(id, CodeBadParams, err.Error())
	}
	key := strings.ToLower(strings.TrimSpace(p.Key))
	if key == "" {
		return hostErr(id, CodeBadParams, "key 必填")
	}
	for _, f := range h.fields {
		if strings.ToLower(f.Key) == key {
			return hostOK(id, map[string]string{"value": h.values[f.Key]})
		}
	}
	return hostErr(id, CodeNotFound, "这份清单没有声明该参数: "+p.Key)
}

// declaredValues 只返回清单声明过的项，读不到配置里遗留的别家键。
func (h *Host) declaredValues() map[string]string {
	out := make(map[string]string, len(h.fields))
	for _, f := range h.fields {
		out[f.Key] = h.values[f.Key]
	}
	return out
}

// decodeParams 解 params；空 params 按空对象处理。
func decodeParams(raw json.RawMessage, out any) error {
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("params 不是合法 JSON: %w", err)
	}
	return nil
}

func normalizeLevel(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "debug", "warn", "error", "info":
		return strings.ToLower(strings.TrimSpace(v))
	}
	return "info"
}

// maskFieldValue 按字段名给日志字段打码：凭据类的值只留末四位。
func maskFieldValue(key string, v any) any {
	if !CredentialKey(key) {
		return v
	}
	return MaskSecret(fmt.Sprint(v))
}
