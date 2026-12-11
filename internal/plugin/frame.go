package plugin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// 宿主调用帧的版本与平台侧限制，取值来自 plugin-api.md 第 3 节。
const (
	// maxLineBytes 是单行上限（16 MB）。
	maxLineBytes = 16 << 20
	// maxStdoutBytes 是单次调用 stdout 总量上限（64 MB）。
	maxStdoutBytes = 64 << 20
	// maxStderrBytes 是保留的 stderr 前若干字节（64 KB）。
	maxStderrBytes = 64 << 10
)

// 错误码是固定集合，插件按码分支；新增码要同时改协议文档与两侧实现。
const (
	CodeUnsupported = "UNSUPPORTED"
	CodeBadParams   = "BAD_PARAMS"
	CodeAuthNeeded  = "AUTH_REQUIRED"
	CodeAuthExpired = "AUTH_EXPIRED"
	CodeRateLimited = "RATE_LIMITED"
	CodeNotFound    = "NOT_FOUND"
	CodeUpstream    = "UPSTREAM"
	CodeTimeout     = "TIMEOUT"
	CodeInternal    = "INTERNAL"
)

// Request 是平台发给插件的请求帧（stdin 一行）。
// 除 v 与 op 外，其余字段按操作取用；args 是自定义动作的参数，平台不解释。
type Request struct {
	V     int             `json:"v"`
	Op    string          `json:"op"`
	Query string          `json:"query,omitempty"`
	Page  int             `json:"page,omitempty"`
	Size  int             `json:"size,omitempty"`
	Repo  string          `json:"repo,omitempty"`
	File  string          `json:"file,omitempty"`
	Owner string          `json:"owner,omitempty"`
	Args  json.RawMessage `json:"args,omitempty"`
}

// Response 是插件的最终响应帧（stdout 一行）。
//
// 载荷字段用 RawMessage 透传：US 本期不渲染仓库页面，也就不解释
// models / files / detail / siblings 的内部结构，只保证不丢内容。
type Response struct {
	OK           bool              `json:"ok"`
	Error        string            `json:"error,omitempty"`
	Offline      bool              `json:"offline,omitempty"`
	Name         string            `json:"name,omitempty"`
	Version      string            `json:"version,omitempty"`
	Capabilities []string          `json:"capabilities,omitempty"`
	Models       json.RawMessage   `json:"models,omitempty"`
	Total        int64             `json:"total,omitempty"`
	Files        json.RawMessage   `json:"files,omitempty"`
	URL          string            `json:"url,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
	Size         int64             `json:"size,omitempty"`
	Detail       json.RawMessage   `json:"detail,omitempty"`
	Siblings     json.RawMessage   `json:"siblings,omitempty"`
	Logo         string            `json:"logo,omitempty"`
	Data         json.RawMessage   `json:"data,omitempty"`
}

// HostFrame 是插件回调宿主的请求帧（stdout 一行，带非空 host 字段）。
type HostFrame struct {
	V      int             `json:"v"`
	ID     string          `json:"id"`
	Host   string          `json:"host"`
	Params json.RawMessage `json:"params,omitempty"`
}

// HostError 是宿主调用失败时的结构化错误。
// retry_after 只在 RATE_LIMITED 出现，单位秒。
type HostError struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	Retry      bool   `json:"retry"`
	RetryAfter int    `json:"retry_after,omitempty"`
}

// HostReply 是宿主对一次宿主调用的回复（stdin 一行）。
type HostReply struct {
	V      int             `json:"v"`
	ID     string          `json:"id"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *HostError      `json:"error,omitempty"`
}

// lineKind 是一行 stdout 的归类结果。
type lineKind int

const (
	lineSkip  lineKind = iota // 日志行、空行
	lineHost                  // 宿主调用帧
	lineFinal                 // 最终响应帧
)

// hostErr 组装一条失败回复。
func hostErr(id, code, msg string) HostReply {
	return HostReply{V: HostProtocol, ID: id, OK: false, Error: &HostError{Code: code, Message: msg}}
}

// hostOK 组装一条成功回复，result 会被序列化成对象。
func hostOK(id string, result any) HostReply {
	raw, err := json.Marshal(result)
	if err != nil {
		return hostErr(id, CodeInternal, "无法序列化宿主结果: "+err.Error())
	}
	return HostReply{V: HostProtocol, ID: id, OK: true, Result: raw}
}

// rateLimited 组装一条限流回复。
func rateLimited(id string, retryAfter int) HostReply {
	return HostReply{V: HostProtocol, ID: id, OK: false, Error: &HostError{
		Code: CodeRateLimited, Message: "调用过于频繁", Retry: true, RetryAfter: retryAfter,
	}}
}

// classify 判断一行 stdout 属于响应、宿主调用还是日志。
//
// 判定顺序按协议 3.3：非空 host 字段是宿主调用；带 ok 字段是最终响应；
// 只有 error 没有 ok 的老写法也认，但带日志特征键（level/time/ts/msg）时当日志跳过。
func classify(line []byte) (lineKind, error) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return lineSkip, nil
	}
	if !json.Valid(line) {
		return lineSkip, errors.New("这一行不是合法 JSON")
	}
	var probe struct {
		Host  string          `json:"host"`
		OK    *bool           `json:"ok"`
		Error *string         `json:"error"`
		Level json.RawMessage `json:"level"`
		Time  json.RawMessage `json:"time"`
		TS    json.RawMessage `json:"ts"`
		Msg   json.RawMessage `json:"msg"`
	}
	if err := json.Unmarshal(line, &probe); err != nil {
		// 是合法 JSON 但不是对象（例如一个数组），只能当噪声跳过。
		return lineSkip, fmt.Errorf("这一行不是 JSON 对象")
	}
	if probe.Host != "" {
		return lineHost, nil
	}
	if probe.OK != nil {
		return lineFinal, nil
	}
	if probe.Error != nil && probe.Level == nil && probe.Time == nil && probe.TS == nil && probe.Msg == nil {
		return lineFinal, nil
	}
	return lineSkip, nil
}
