package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"unionstudionode/internal/store"
)

// newTestManager 造一个独立的管理器：配置与插件目录都在临时目录里。
func newTestManager(t *testing.T) (*Manager, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Load(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("加载配置失败: %v", err)
	}
	return New(filepath.Join(dir, "plugins"), st), st
}

func writePlugin(t *testing.T, m *Manager, id, manifest string, extra map[string]string) {
	t.Helper()
	dir := filepath.Join(m.Root(), id)
	writeFile(t, dir, ManifestFile, manifest)
	for name, content := range extra {
		writeFile(t, dir, name, content)
	}
}

// 目录里的「不是插件」与「插件坏了」要分开：前者静默跳过，后者要能看见原因。
func TestManagerScan(t *testing.T) {
	m, _ := newTestManager(t)
	writePlugin(t, m, "ok", `{"id":"ok","name":"好的","kind":"repo-container"}`, nil)
	writePlugin(t, m, "broken", `{"id":"broken","name":"坏的","entry":"../x"}`, nil)
	writeFile(t, m.Root(), "notes/readme.txt", "不是插件目录")
	writeFile(t, m.Root(), "loose.txt", "散落的文件")

	if err := m.Reload(context.Background()); err != nil {
		t.Fatalf("扫描失败: %v", err)
	}
	list := m.List()
	if len(list) != 2 {
		t.Fatalf("应只有两个插件，得到 %d 个: %+v", len(list), list)
	}
	for _, info := range list {
		switch info.ID {
		case "ok":
			if !info.Loaded || info.Kind != KindContainer {
				t.Fatalf("容器应装入即加载: %+v", info)
			}
		case "broken":
			if info.Loaded || !strings.Contains(info.Error, "entry") {
				t.Fatalf("坏清单要给出原因: %+v", info)
			}
		default:
			t.Fatalf("多出插件 %s", info.ID)
		}
	}
}

func TestManagerRejectsIDMismatch(t *testing.T) {
	m, _ := newTestManager(t)
	writePlugin(t, m, "demo", `{"id":"other","name":"示例","kind":"repo-container"}`, nil)
	if err := m.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	info, ok := m.Info("demo")
	if !ok || info.Loaded || !strings.Contains(info.Error, "不一致") {
		t.Fatalf("目录名与清单 id 不一致应报错: %+v", info)
	}
}

func TestManagerCallGating(t *testing.T) {
	m, _ := newTestManager(t)
	writePlugin(t, m, "demo", `{"id":"demo","name":"示例","kind":"repo-container"}`, nil)
	if err := m.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}

	if _, err := m.Call(context.Background(), "nope", "ping", nil); !errors.Is(err, ErrUnknown) {
		t.Fatalf("未知插件应回 ErrUnknown，得到 %v", err)
	}
	if _, err := m.Call(context.Background(), "demo", "ping", nil); !errors.Is(err, ErrContainer) {
		t.Fatalf("容器形态不该起进程，得到 %v", err)
	}
	if _, err := m.Call(context.Background(), "demo", "  ", nil); !errors.Is(err, ErrBadParams) {
		t.Fatalf("空 op 应回 ErrBadParams，得到 %v", err)
	}

	// 停用之后一律按未加载处理。
	writePlugin(t, m, "live", `{"id":"live","name":"活的","entry":"x","capabilities":["search"]}`, map[string]string{"x": "x"})
	if err := m.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := m.SetEnabled(context.Background(), "live", false); err != nil {
		t.Fatal(err)
	}
	if info, _ := m.Info("live"); info.Enabled || info.Loaded {
		t.Fatalf("停用后应是未启用且未加载: %+v", info)
	}
	if _, err := m.Call(context.Background(), "live", "search", nil); !errors.Is(err, ErrNotLoaded) {
		t.Fatalf("停用的插件应回 ErrNotLoaded，得到 %v", err)
	}
}

// 能力协商：没声明的动作在起进程之前就拒绝。
func TestManagerCapabilityGate(t *testing.T) {
	m, _ := newTestManager(t)
	writePlugin(t, m, "demo", `{"id":"demo","name":"示例","entry":"x","capabilities":["search","echo"]}`,
		map[string]string{"x": "x"})
	if err := m.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	// 进程是假的（x 不是可执行文件），describe 会失败，这里只看能力判断。
	if _, err := m.Call(context.Background(), "demo", "bulk", nil); !errors.Is(err, ErrNotLoaded) &&
		!errors.Is(err, ErrCapability) {
		t.Fatalf("未声明的动作应被拒绝，得到 %v", err)
	}
	if opAllowed("search", nil) != true {
		t.Fatal("没声明能力的老插件至少支持检索")
	}
	if opAllowed("files", nil) != false {
		t.Fatal("没声明能力时其余内置操作不放行")
	}
	if opAllowed("bulk", []string{"bulk"}) != true {
		t.Fatal("声明过的自定义动作应放行")
	}
	if opAllowed("describe", nil) != true {
		t.Fatal("describe 永远放行")
	}
}

// 参数合并：空值与打码值都不能把已存的令牌冲掉。
func TestManagerValuesMerge(t *testing.T) {
	m, st := newTestManager(t)
	writePlugin(t, m, "demo", `{"id":"demo","name":"示例","kind":"repo-container","config":[
		{"key":"token","type":"password"},{"key":"max_items","type":"number"}]}`, nil)
	if err := m.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := m.SetValues(ctx, "demo", map[string]string{"token": "abcdef123456", "max_items": "10"}); err != nil {
		t.Fatal(err)
	}
	info, _ := m.Info("demo")
	for _, f := range info.Fields {
		if f.Key == "token" && f.Value != "***3456" {
			t.Fatalf("凭据应打码成末四位，得到 %q", f.Value)
		}
		if f.Key == "max_items" && f.Value != "10" {
			t.Fatalf("普通参数应原样返回，得到 %q", f.Value)
		}
	}

	// 界面把打码值原样回传 = 沿用原值。
	if err := m.SetValues(ctx, "demo", map[string]string{"token": "***3456", "max_items": ""}); err != nil {
		t.Fatal(err)
	}
	cfg, _ := st.PluginConfig("demo")
	if cfg.Values["token"] != "abcdef123456" {
		t.Fatalf("打码值回传不该覆盖令牌，得到 %q", cfg.Values["token"])
	}
	if cfg.Values["max_items"] != "10" {
		t.Fatalf("空值不该覆盖旧值，得到 %q", cfg.Values["max_items"])
	}

	// 未声明的键不落盘。
	if err := m.SetValues(ctx, "demo", map[string]string{"other": "x"}); err != nil {
		t.Fatal(err)
	}
	cfg, _ = st.PluginConfig("demo")
	if _, ok := cfg.Values["other"]; ok {
		t.Fatal("未声明的参数不该被保存")
	}
}

func TestManagerUninstall(t *testing.T) {
	m, st := newTestManager(t)
	writePlugin(t, m, "demo", `{"id":"demo","name":"示例","kind":"repo-container"}`, nil)
	if err := m.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := st.PutPlugin(store.PluginConfig{ID: "demo"}); err != nil {
		t.Fatal(err)
	}
	if err := m.Uninstall("demo"); err != nil {
		t.Fatalf("移除失败: %v", err)
	}
	if _, ok := m.Info("demo"); ok {
		t.Fatal("移除后列表里不该还有它")
	}
	if _, err := os.Stat(filepath.Join(m.Root(), "demo")); err == nil {
		t.Fatal("插件目录应被删除")
	}
	if _, ok := st.PluginConfig("demo"); ok {
		t.Fatal("插件配置应被摘除")
	}
	if err := m.Uninstall("demo"); !errors.Is(err, ErrUnknown) {
		t.Fatalf("再移除一次应回 ErrUnknown，得到 %v", err)
	}
	if err := m.Uninstall("../etc"); !errors.Is(err, ErrBadParams) {
		t.Fatalf("非法 id 应回 ErrBadParams，得到 %v", err)
	}
}

// 端到端：真起一个进程，describe 拿到展示名与能力，再执行一次自定义动作。
// 用测试二进制本身当插件入口，省掉单独编译一个可执行文件。
func TestManagerLoadsAndCalls(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Skipf("取不到测试二进制路径: %v", err)
	}
	m, _ := newTestManager(t)
	entry := "helper" + filepath.Ext(exe)
	copyFile(t, exe, filepath.Join(m.Root(), "demo", entry))

	writePlugin(t, m, "demo", `{
		"id":"demo","name":"未加载前的名字","entry":"`+entry+`",
		"args":["-test.run=TestPluginHelperProcess","--"],
		"capabilities":["echo"],
		"timeout_sec":20}`, nil)

	t.Setenv("GO_PLUGIN_HELPER", "1")
	t.Setenv("GO_PLUGIN_MODE", "describe")
	if err := m.Reload(context.Background()); err != nil {
		t.Fatalf("扫描失败: %v", err)
	}
	info, _ := m.Info("demo")
	if !info.Loaded {
		t.Fatalf("应加载成功: %+v", info)
	}
	if info.Name != "Helper" || info.Version != "9.9.9" {
		t.Fatalf("describe 的展示名应覆盖清单: %+v", info)
	}
	if len(info.Capable) != 2 {
		t.Fatalf("能力清单应来自 describe: %v", info.Capable)
	}

	// 换一个模式再调用：同一个插件目录，进程每次都是新的。
	t.Setenv("GO_PLUGIN_MODE", "echo")
	resp, err := m.Call(context.Background(), "demo", "echo", map[string]json.RawMessage{
		"op":    []byte(`"echo"`),
		"query": []byte(`"qwen"`),
		"extra": []byte(`{"a":1}`),
	})
	if err != nil {
		t.Fatalf("调用失败: %v", err)
	}
	if !resp.OK {
		t.Fatalf("响应应为成功: %+v", resp)
	}
	if !strings.Contains(string(resp.Data), `"query":"qwen"`) {
		t.Fatalf("query 应按协议落到帧字段: %s", resp.Data)
	}
	if !strings.Contains(string(resp.Data), `"extra":{"a":1}`) {
		t.Fatalf("未识别的字段应原样进 args: %s", resp.Data)
	}
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	in, err := os.Open(src)
	if err != nil {
		t.Fatalf("打开 %s 失败: %v", src, err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		t.Fatalf("写入 %s 失败: %v", dst, err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		t.Fatalf("拷贝失败: %v", err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
}
