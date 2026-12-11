package plugin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestPluginHelperProcess 不是真的测试：它以「插件进程」的身份被 Runner 拉起来，
// 同一个测试二进制换个环境变量就当插件用，省掉为测试单独编译一个可执行文件。
func TestPluginHelperProcess(t *testing.T) {
	if os.Getenv("GO_PLUGIN_HELPER") != "1" {
		return
	}
	mode := os.Getenv("GO_PLUGIN_MODE")
	rd := bufio.NewReader(os.Stdin)
	line, _ := rd.ReadString('\n')
	var req Request
	_ = json.Unmarshal([]byte(strings.TrimSpace(line)), &req)
	w := bufio.NewWriter(os.Stdout)
	emit := func(s string) {
		fmt.Fprintln(w, s)
		_ = w.Flush()
	}

	switch mode {
	case "describe":
		emit(`{"ok":true,"name":"Helper","version":"9.9.9","capabilities":["search","echo"]}`)
	case "echo":
		out, _ := json.Marshal(map[string]any{"ok": true, "data": req})
		emit(string(out))
	case "host":
		emit(`{"v":1,"id":"h1","host":"secret.get","params":{"key":"token"}}`)
		replyLine, _ := rd.ReadString('\n')
		var rep HostReply
		_ = json.Unmarshal([]byte(strings.TrimSpace(replyLine)), &rep)
		value := ""
		if rep.OK {
			var m map[string]string
			_ = json.Unmarshal(rep.Result, &m)
			value = m["value"]
		}
		out, _ := json.Marshal(map[string]any{"ok": true, "data": map[string]string{"value": value}})
		emit(string(out))
	case "noisy":
		emit(`{"level":"info","msg":"starting"}`)
		emit(`{"ok":true,"name":"Noisy"}`)
	case "legacy":
		emit(`{"error":"boom"}`)
	case "badjson":
		emit(`this is not json`)
	case "silent":
		fmt.Fprintln(os.Stderr, "fatal: missing runtime")
		os.Exit(1)
	case "hang":
		time.Sleep(3 * time.Second)
		emit(`{"ok":true}`)
	}
	os.Exit(0)
}

// helperRunner 把测试二进制本身当插件入口。
func helperRunner(t *testing.T, mode string, timeout time.Duration) *Runner {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("取测试二进制路径失败: %v", err)
	}
	return &Runner{
		Dir:     filepath.Dir(exe),
		Entry:   filepath.Base(exe),
		Args:    []string{"-test.run=TestPluginHelperProcess", "--"},
		Timeout: timeout,
		Env:     []string{"GO_PLUGIN_HELPER=1", "GO_PLUGIN_MODE=" + mode},
	}
}

func TestRunnerDescribe(t *testing.T) {
	r := helperRunner(t, "describe", 20*time.Second)
	resp, stderr, err := r.Call(context.Background(), Request{Op: "describe"}, testHost(nil, nil))
	if err != nil {
		t.Fatalf("调用失败: %v (stderr=%s)", err, stderr)
	}
	if !resp.OK || resp.Name != "Helper" || resp.Version != "9.9.9" {
		t.Fatalf("响应不对: %+v", resp)
	}
	if len(resp.Capabilities) != 2 || resp.Capabilities[0] != "search" {
		t.Fatalf("能力清单不对: %v", resp.Capabilities)
	}
}

// 插件中途回调宿主，宿主回复要能被插件读到，最终响应里带回结果。
func TestRunnerHostCall(t *testing.T) {
	r := helperRunner(t, "host", 20*time.Second)
	h := testHost(map[string]string{"token": "abc"}, nil)
	resp, _, err := r.Call(context.Background(), Request{Op: "echo"}, h)
	if err != nil {
		t.Fatalf("调用失败: %v", err)
	}
	var data struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data.Value != "abc" {
		t.Fatalf("插件应拿到宿主给的令牌，得到 %q", data.Value)
	}
}

// stdout 混进日志行要跳过，不能把日志当结果。
func TestRunnerSkipsLogLines(t *testing.T) {
	r := helperRunner(t, "noisy", 20*time.Second)
	resp, _, err := r.Call(context.Background(), Request{Op: "describe"}, nil)
	if err != nil {
		t.Fatalf("调用失败: %v", err)
	}
	if resp.Name != "Noisy" {
		t.Fatalf("应拿到真正的响应，得到 %+v", resp)
	}
}

// 老写法（只有 error 没有 ok）也要认。
func TestRunnerLegacyErrorLine(t *testing.T) {
	r := helperRunner(t, "legacy", 20*time.Second)
	resp, _, err := r.Call(context.Background(), Request{Op: "search"}, nil)
	if err != nil {
		t.Fatalf("调用失败: %v", err)
	}
	if resp.OK || resp.Error != "boom" {
		t.Fatalf("老写法的失败响应应被识别，得到 %+v", resp)
	}
}

// 进程崩掉时把 stderr 的摘要带出来，否则用户只能看到「没有返回结果」。
func TestRunnerExitsWithStderr(t *testing.T) {
	r := helperRunner(t, "silent", 20*time.Second)
	_, stderr, err := r.Call(context.Background(), Request{Op: "search"}, nil)
	if !errors.Is(err, ErrNoOutput) {
		t.Fatalf("应归类为没有结果，得到 %v", err)
	}
	if !strings.Contains(err.Error(), "missing runtime") {
		t.Fatalf("错误信息应带 stderr 摘要，得到 %q", err.Error())
	}
	if !strings.Contains(stderr, "missing runtime") {
		t.Fatalf("stderr 应原样返回: %q", stderr)
	}
}

func TestRunnerInvalidJSON(t *testing.T) {
	r := helperRunner(t, "badjson", 20*time.Second)
	_, _, err := r.Call(context.Background(), Request{Op: "search"}, nil)
	if err == nil || !strings.Contains(err.Error(), "不是合法 JSON") {
		t.Fatalf("应报输出的不是合法 JSON，得到 %v", err)
	}
}

// 超时是整次调用的 deadline，插件不返回就必须被杀掉，不能无限等。
func TestRunnerTimeout(t *testing.T) {
	r := helperRunner(t, "hang", 300*time.Millisecond)
	start := time.Now()
	_, _, err := r.Call(context.Background(), Request{Op: "search"}, nil)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("应归类为超时，得到 %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("超时后应尽快返回，实际用了 %s", elapsed)
	}
}

// 请求字段要按协议落到帧上，args 原样转发。
func TestRunnerPassesRequestFields(t *testing.T) {
	r := helperRunner(t, "echo", 20*time.Second)
	req := Request{Op: "bulk", Repo: "org/repo", File: "a.bin", Query: "q", Page: 2, Size: 30,
		Args: json.RawMessage(`{"files":["x"]}`)}
	resp, _, err := r.Call(context.Background(), req, nil)
	if err != nil {
		t.Fatalf("调用失败: %v", err)
	}
	var echoed Request
	if err := json.Unmarshal(resp.Data, &echoed); err != nil {
		t.Fatal(err)
	}
	if echoed.V != ProtocolVersion {
		t.Fatalf("v 应补成协议版本，得到 %d", echoed.V)
	}
	if echoed.Op != "bulk" || echoed.Repo != "org/repo" || echoed.Query != "q" ||
		echoed.Page != 2 || echoed.Size != 30 || echoed.File != "a.bin" {
		t.Fatalf("字段没按协议传过去: %+v", echoed)
	}
	if string(echoed.Args) != `{"files":["x"]}` {
		t.Fatalf("args 应原样转发，得到 %s", echoed.Args)
	}
}

func TestReadLineTooLong(t *testing.T) {
	rd := bufio.NewReader(strings.NewReader(strings.Repeat("x", 100) + "\n"))
	if _, err := readLine(rd, 10); !errors.Is(err, errLineTooLong) {
		t.Fatalf("超过上限应报错，得到 %v", err)
	}
}

func TestReadLineKeepsEmptyLine(t *testing.T) {
	rd := bufio.NewReader(strings.NewReader("\n{}"))
	line, err := readLine(rd, 1024)
	if err != nil || string(line) != "\n" {
		t.Fatalf("空行应原样返回，得到 %q err=%v", line, err)
	}
}
