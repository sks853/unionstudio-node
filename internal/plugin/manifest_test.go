package plugin

import (
	"strings"
	"testing"
	"time"
)

// 清单是唯一入口：解析宽松一点（多一个字段不该装不上），但身份、类型与
// 入口这类决定「装到哪、能不能起」的字段必须卡死。
func TestParseManifestMinimal(t *testing.T) {
	m, err := ParseManifest([]byte(`{
		"id": "demo_1",
		"name": "示例",
		"entry": "demo.exe"
	}`))
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if m.Kind != KindSource {
		t.Fatalf("kind 缺省应为 repo-source，得到 %q", m.Kind)
	}
	if m.Container != DefaultContainer || m.UI.Layout != DefaultLayout || m.UI.Mode != ModeDeclarative {
		t.Fatalf("缺省归属不对: %+v", m)
	}
	if m.TimeoutSec != 30 || m.Timeout() != 30*time.Second {
		t.Fatalf("timeout 缺省应为 30，得到 %d", m.TimeoutSec)
	}
}

func TestParseManifestWithBOM(t *testing.T) {
	raw := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"id":"a","name":"A","entry":"a.exe"}`)...)
	if _, err := ParseManifest(raw); err != nil {
		t.Fatalf("带 BOM 的清单应能解析: %v", err)
	}
}

func TestParseManifestRejects(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"空 id", `{"id":"","name":"A","entry":"a"}`, "id"},
		{"id 带空格", `{"id":"a b","name":"A","entry":"a"}`, "id"},
		{"id 太长", `{"id":"` + strings.Repeat("a", 65) + `","name":"A","entry":"a"}`, "id"},
		{"缺 name", `{"id":"a","entry":"a"}`, "name"},
		{"未知 kind", `{"id":"a","name":"A","kind":"weird","entry":"a"}`, "kind"},
		{"缺 entry", `{"id":"a","name":"A"}`, "entry"},
		{"绝对 entry", `{"id":"a","name":"A","entry":"/usr/bin/x"}`, "entry"},
		{"上跳 entry", `{"id":"a","name":"A","entry":"../x"}`, "entry"},
		{"非 JSON", `{`, "JSON"},
	}
	for _, c := range cases {
		if _, err := ParseManifest([]byte(c.raw)); err == nil {
			t.Fatalf("%s：应拒绝", c.name)
		} else if !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s：错误信息应提到 %q，得到 %q", c.name, c.want, err.Error())
		}
	}
}

// 容器形态只读清单，不需要入口。
func TestParseManifestContainerWithoutEntry(t *testing.T) {
	m, err := ParseManifest([]byte(`{"id":"c","name":"容器","kind":"repo-container"}`))
	if err != nil {
		t.Fatalf("容器不应要求 entry: %v", err)
	}
	if m.Kind != KindContainer {
		t.Fatalf("kind 应为容器，得到 %q", m.Kind)
	}
}

func TestParseManifestClamps(t *testing.T) {
	m, err := ParseManifest([]byte(`{"id":"a","name":"A","entry":"a","timeout_sec":9999}`))
	if err != nil {
		t.Fatal(err)
	}
	if m.TimeoutSec != 600 {
		t.Fatalf("超上限应夹到 600，得到 %d", m.TimeoutSec)
	}
	m, err = ParseManifest([]byte(`{"id":"a","name":"A","entry":"a","timeout_sec":-3}`))
	if err != nil {
		t.Fatal(err)
	}
	if m.TimeoutSec != 30 {
		t.Fatalf("非正数应按缺省 30，得到 %d", m.TimeoutSec)
	}
}

func TestNormalizeCapabilities(t *testing.T) {
	m, err := ParseManifest([]byte(`{"id":"a","name":"A","entry":"a",
		"capabilities":[" Search ","FILES","search","", "bulk"]}`))
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(m.Capabilities, ",")
	if got != "search,files,bulk" {
		t.Fatalf("能力应归一为小写去重，得到 %q", got)
	}
	if !m.HasCapability("SEARCH") {
		t.Fatal("HasCapability 应忽略大小写")
	}
}

func TestNormalizeFields(t *testing.T) {
	m, err := ParseManifest([]byte(`{"id":"a","name":"A","entry":"a","config":[
		{"key":"token","label":"","type":"password"},
		{"key":"Bad-Key","type":"text"},
		{"key":"token","type":"text"},
		{"key":"mode","type":"select"},
		{"key":"level","type":"select","options":[{"value":"a","label":""},{"value":"a"},{"value":""}]},
		{"key":"count","type":"number","required":true},
		{"key":"weird","type":"textarea"}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(m.Config))
	for _, f := range m.Config {
		keys = append(keys, f.Key+":"+f.Type)
	}
	want := "token:password,mode:text,level:select,count:number,weird:text"
	if strings.Join(keys, ",") != want {
		t.Fatalf("字段归一结果不对:\n得到 %v\n期望 %s", keys, want)
	}
	if m.Config[0].Label != "token" {
		t.Fatalf("空 label 应回落到 key，得到 %q", m.Config[0].Label)
	}
	if len(m.Config[2].Options) != 1 || m.Config[2].Options[0].Label != "a" {
		t.Fatalf("选项应去重并补 label: %+v", m.Config[2].Options)
	}
	if !m.Config[3].Required {
		t.Fatal("required 应保留")
	}
}

func TestLoadManifestChecksEntryExists(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "plugin.json", `{"id":"a","name":"A","entry":"missing.exe"}`)
	if _, err := LoadManifest(dir); err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("entry 不存在应报错，得到 %v", err)
	}
	writeFile(t, dir, "a.exe", "x")
	writeFile(t, dir, "plugin.json", `{"id":"a","name":"A","entry":"a.exe"}`)
	if _, err := LoadManifest(dir); err != nil {
		t.Fatalf("entry 存在应通过: %v", err)
	}
}
