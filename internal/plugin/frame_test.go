package plugin

import "testing"

// 一行 stdout 的归类决定「这是结果、这是宿主调用、还是日志」。
// 判错的代价是拿日志当结果，或者把真正的响应丢掉。
func TestClassify(t *testing.T) {
	cases := []struct {
		name string
		line string
		want lineKind
	}{
		{"成功响应", `{"ok":true,"models":[]}`, lineFinal},
		{"失败响应", `{"ok":false,"error":"boom"}`, lineFinal},
		{"老写法只有 error", `{"error":"boom"}`, lineFinal},
		{"带 level 的日志", `{"error":"boom","level":"warn"}`, lineSkip},
		{"带 msg 的日志", `{"error":"boom","msg":"x"}`, lineSkip},
		{"带 time 的日志", `{"error":"boom","time":"2026-01-01"}`, lineSkip},
		{"带 ts 的日志", `{"error":"boom","ts":1}`, lineSkip},
		{"宿主调用", `{"v":1,"id":"h1","host":"config.get"}`, lineHost},
		{"空对象", `{}`, lineSkip},
		{"空行", `   `, lineSkip},
		{"非 JSON", `hello`, lineSkip},
		{"JSON 但不是对象", `[1,2]`, lineSkip},
	}
	for _, c := range cases {
		got, err := classify([]byte(c.line))
		if got != c.want {
			t.Fatalf("%s：归类错误，得到 %v", c.name, got)
		}
		if err != nil && c.want == lineFinal {
			t.Fatalf("%s：不该报错: %v", c.name, err)
		}
	}
}

// 宿主调用优先于 ok 判断：带 host 的行永远不是响应。
func TestClassifyHostBeatsOK(t *testing.T) {
	got, _ := classify([]byte(`{"ok":true,"host":"notify","id":"h2"}`))
	if got != lineHost {
		t.Fatalf("带 host 的行应归为宿主调用，得到 %v", got)
	}
}
