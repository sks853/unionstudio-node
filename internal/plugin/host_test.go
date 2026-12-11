package plugin

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func testHost(values map[string]string, logs *[]string) *Host {
	fields := []Field{
		{Key: "token", Type: FieldPassword},
		{Key: "max_items", Type: FieldNumber},
	}
	return newHost(HostOptions{
		ID:     "demo",
		Fields: fields,
		Values: values,
		State:  &hostState{},
		Now:    func() time.Time { return time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC) },
		Logf: func(level, msg string) {
			if logs != nil {
				*logs = append(*logs, level+" "+msg)
			}
		},
	})
}

func hostCall(t *testing.T, h *Host, host string, params string) HostReply {
	t.Helper()
	raw := json.RawMessage(params)
	if params == "" {
		raw = nil
	}
	return h.Handle(HostFrame{V: HostProtocol, ID: "h1", Host: host, Params: raw})
}

// 只返回清单声明过的项：配置里遗留的别家键不能漏给插件。
func TestHostConfigGetOnlyDeclared(t *testing.T) {
	h := testHost(map[string]string{"token": "t", "max_items": "5", "stale": "x"}, nil)
	reply := hostCall(t, h, "config.get", "")
	if !reply.OK {
		t.Fatalf("config.get 应成功: %+v", reply.Error)
	}
	var got map[string]string
	if err := json.Unmarshal(reply.Result, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["token"] != "t" || got["max_items"] != "5" {
		t.Fatalf("只应返回声明过的项，得到 %v", got)
	}
	if _, ok := got["stale"]; ok {
		t.Fatal("未声明的键不该返回")
	}
}

func TestHostSecretGet(t *testing.T) {
	h := testHost(map[string]string{"token": "abc"}, nil)
	reply := hostCall(t, h, "secret.get", `{"key":"TOKEN"}`)
	if !reply.OK {
		t.Fatalf("键名查找应忽略大小写: %+v", reply.Error)
	}
	var got map[string]string
	_ = json.Unmarshal(reply.Result, &got)
	if got["value"] != "abc" {
		t.Fatalf("值不对: %v", got)
	}

	reply = hostCall(t, h, "secret.get", `{"key":"nope"}`)
	if reply.OK || reply.Error == nil || reply.Error.Code != CodeNotFound {
		t.Fatalf("未声明的键应回 NOT_FOUND，得到 %+v", reply)
	}
	reply = hostCall(t, h, "secret.get", `{}`)
	if reply.OK || reply.Error.Code != CodeBadParams {
		t.Fatalf("缺 key 应回 BAD_PARAMS，得到 %+v", reply)
	}
}

// 宿主替插件打码：插件不需要自己判断哪些字段是凭据。
func TestHostLogMasksCredentialFields(t *testing.T) {
	var logs []string
	h := testHost(map[string]string{"token": "abcdef123456"}, &logs)
	reply := hostCall(t, h, "log.write",
		`{"level":"warn","msg":"retry","fields":{"token":"abcdef123456","attempt":2}}`)
	if !reply.OK {
		t.Fatalf("log.write 应成功: %+v", reply.Error)
	}
	if len(logs) != 1 {
		t.Fatalf("应记一条日志，得到 %v", logs)
	}
	if strings.Contains(logs[0], "abcdef123456") {
		t.Fatalf("凭据原文不应出现在日志里: %s", logs[0])
	}
	if !strings.Contains(logs[0], "***3456") {
		t.Fatalf("应保留末四位: %s", logs[0])
	}
	if !strings.Contains(logs[0], "attempt=2") {
		t.Fatalf("非凭据字段原样保留: %s", logs[0])
	}
}

func TestHostLogRejectsEmptyMsg(t *testing.T) {
	h := testHost(nil, nil)
	reply := hostCall(t, h, "log.write", `{"level":"info","msg":"  "}`)
	if reply.OK || reply.Error.Code != CodeBadParams {
		t.Fatalf("空 msg 应回 BAD_PARAMS，得到 %+v", reply)
	}
}

func TestHostNotifyRateLimit(t *testing.T) {
	h := testHost(nil, nil)
	for i := 0; i < notifyPerMinute; i++ {
		if reply := hostCall(t, h, "notify", `{"level":"info","text":"x"}`); !reply.OK {
			t.Fatalf("第 %d 条应通过: %+v", i+1, reply.Error)
		}
	}
	reply := hostCall(t, h, "notify", `{"text":"too many"}`)
	if reply.OK || reply.Error.Code != CodeRateLimited {
		t.Fatalf("超限应回 RATE_LIMITED，得到 %+v", reply)
	}
	if reply.Error.RetryAfter < 1 || !reply.Error.Retry {
		t.Fatalf("限流应给 retry_after 与 retry=true: %+v", reply.Error)
	}

	// 一分钟之后窗口滑过去了，应重新放行。
	state := h.state
	state.mu.Lock()
	for i := range state.sends {
		state.sends[i] = state.sends[i].Add(-2 * time.Minute)
	}
	state.mu.Unlock()
	if reply := hostCall(t, h, "notify", `{"text":"again"}`); !reply.OK {
		t.Fatalf("窗口滑过后应放行: %+v", reply.Error)
	}
}

// 下载队列本期不接入，白名单里的方法也要明确回 UNSUPPORTED，
// 不能假装成功让插件以为文件已经在下了。
func TestHostDownloadUnsupported(t *testing.T) {
	h := testHost(nil, nil)
	for _, m := range []string{"download.enqueue", "download.status", "download.list", "download.cancel"} {
		reply := hostCall(t, h, m, `{}`)
		if reply.OK || reply.Error == nil || reply.Error.Code != CodeUnsupported {
			t.Fatalf("%s 应回 UNSUPPORTED，得到 %+v", m, reply)
		}
	}
}

func TestHostUnknownMethod(t *testing.T) {
	h := testHost(nil, nil)
	reply := hostCall(t, h, "shell.exec", `{}`)
	if reply.OK || reply.Error.Code != CodeUnsupported {
		t.Fatalf("白名单外的方法应回 UNSUPPORTED，得到 %+v", reply)
	}
}

func TestHostProgress(t *testing.T) {
	h := testHost(nil, nil)
	if reply := hostCall(t, h, "progress.report", `{"done":3,"total":10}`); !reply.OK {
		t.Fatalf("progress.report 应成功: %+v", reply.Error)
	}
	h.state.mu.Lock()
	p := h.state.progress
	h.state.mu.Unlock()
	if p.Phase != "working" || p.Done != 3 || p.Total != 10 {
		t.Fatalf("进度记录不对: %+v", p)
	}
}
