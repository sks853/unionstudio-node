package web

import (
	"bytes"
	"strings"
	"testing"
)

// 页面模板是唯一的用户界面入口，渲染失败等于整个管理页打不开。
// 这里只验证三件事：能渲染、标题与版本被替换、输出里不留模板动作。
func TestRenderIndex(t *testing.T) {
	var buf bytes.Buffer
	if err := Render(&buf, "index.html", Page{Title: "UnionStudioNode", Version: "9.9.9"}); err != nil {
		t.Fatalf("渲染失败: %v", err)
	}
	out := buf.String()

	for _, want := range []string{
		"<title>UnionStudioNode</title>",
		`name="app-version" content="9.9.9"`,
		"<!DOCTYPE html>",
		"</html>",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("渲染结果缺少 %q", want)
		}
	}
	if strings.Contains(out, "{{") {
		t.Fatal("渲染结果里仍残留模板动作")
	}
}

// 版本号里的特殊字符要按 HTML 转义处理，不能原样拼进属性。
func TestRenderEscapesVersion(t *testing.T) {
	var buf bytes.Buffer
	if err := Render(&buf, "index.html", Page{Title: "X", Version: `a"b`}); err != nil {
		t.Fatalf("渲染失败: %v", err)
	}
	if strings.Contains(buf.String(), `content="a"b"`) {
		t.Fatal("版本号没有被转义")
	}
}
