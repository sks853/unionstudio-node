package plugin

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// makeZip 在临时目录里造一个包，返回路径。
func makeZip(t *testing.T, files map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("造包失败: %v", err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("造包失败: %v", err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("造包失败: %v", err)
	}
	path := filepath.Join(t.TempDir(), "pkg.zip")
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("写包失败: %v", err)
	}
	return path
}

func openPackage(t *testing.T, path string) (*zip.ReadCloser, *Package) {
	t.Helper()
	zr, err := zip.OpenReader(path)
	if err != nil {
		t.Fatalf("打开包失败: %v", err)
	}
	pkg, err := ReadPackage(&zr.Reader)
	if err != nil {
		zr.Close()
		t.Fatalf("读包失败: %v", err)
	}
	return zr, pkg
}

func TestReadPackageFlat(t *testing.T) {
	zr, pkg := openPackage(t, makeZip(t, map[string]string{
		"plugin.json": `{"id":"demo","name":"示例","entry":"demo.exe"}`,
		"demo.exe":    "bin",
		"README.md":   "hi",
	}))
	defer zr.Close()
	if pkg.Prefix != "" {
		t.Fatalf("清单在根目录时前缀应为空，得到 %q", pkg.Prefix)
	}
	names := make([]string, 0, len(pkg.Files))
	for _, f := range pkg.Files {
		names = append(names, f.Name)
	}
	joined := strings.Join(names, ",")
	for _, want := range []string{"plugin.json", "demo.exe", "README.md"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("包内文件应包含 %s，得到 %v", want, names)
		}
	}
}

// 多套一层目录是允许的：平台取层级最浅的清单，只解压它所在目录。
func TestReadPackageNested(t *testing.T) {
	zr, pkg := openPackage(t, makeZip(t, map[string]string{
		"demo-1.0.0/plugin.json": `{"id":"demo","name":"示例","entry":"demo.exe"}`,
		"demo-1.0.0/demo.exe":    "bin",
		"other/plugin.json":      `{"id":"other","name":"另一个","entry":"x"}`,
	}))
	defer zr.Close()
	if pkg.Prefix != "demo-1.0.0/" {
		t.Fatalf("应取层级最浅的清单，前缀得到 %q", pkg.Prefix)
	}
	if pkg.Manifest.ID != "demo" {
		t.Fatalf("清单取错了: %+v", pkg.Manifest)
	}
	for _, f := range pkg.Files {
		if strings.HasPrefix(f.Name, "other/") || strings.HasPrefix(f.Name, "demo-1.0.0/") {
			t.Fatalf("解压范围应相对清单目录，得到 %q", f.Name)
		}
	}
}

func TestReadPackageRejects(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"没有清单", map[string]string{"a.exe": "x"}, "plugin.json"},
		{"清单非法", map[string]string{"plugin.json": `{"id":"bad id","name":"A","entry":"a"}`}, "id"},
		{"entry 缺失声明", map[string]string{"plugin.json": `{"id":"a","name":"A"}`}, "entry"},
	}
	for _, c := range cases {
		path := makeZip(t, c.files)
		zr, err := zip.OpenReader(path)
		if err != nil {
			t.Fatal(err)
		}
		_, err = ReadPackage(&zr.Reader)
		zr.Close()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s：应报含 %q 的错误，得到 %v", c.name, c.want, err)
		}
	}
}

// 包里的路径越界要在解压前就拦住。
func TestReadPackageRejectsTraversal(t *testing.T) {
	path := makeZip(t, map[string]string{
		"plugin.json":  `{"id":"a","name":"A","entry":"a.exe"}`,
		"../escape.sh": "x",
	})
	zr, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	if _, err := ReadPackage(&zr.Reader); err == nil {
		t.Fatal("含 .. 的条目应被拒绝")
	}
}

func TestPackageExtractWritesFiles(t *testing.T) {
	zr, pkg := openPackage(t, makeZip(t, map[string]string{
		"plugin.json":            `{"id":"a","name":"A","entry":"sub/a.exe"}`,
		"sub/a.exe":              "bin",
		"sub/data/config.json":   "{}",
		"__MACOSX/._plugin.json": "junk",
	}))
	defer zr.Close()
	dst := t.TempDir()
	if err := pkg.Extract(dst); err != nil {
		t.Fatalf("解压失败: %v", err)
	}
	for _, rel := range []string{"plugin.json", "sub/a.exe", "sub/data/config.json"} {
		if _, err := os.Stat(filepath.Join(dst, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("缺少 %s: %v", rel, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dst, "__MACOSX")); err == nil {
		t.Fatal("打包工具的噪声目录不该被解出来")
	}
	if _, err := LoadManifest(dst); err != nil {
		t.Fatalf("解出来的目录应能通过清单校验: %v", err)
	}
}

// ---------- 与管理器串起来 ----------

func TestManagerInstallAndUpgrade(t *testing.T) {
	m, st := newTestManager(t)

	first := makeZip(t, map[string]string{
		"plugin.json": `{"id":"demo","name":"示例","version":"1.0.0","kind":"repo-container",
			"config":[{"key":"token","type":"password"}]}`,
	})
	inst, err := m.Install(context.Background(), first)
	if err != nil {
		t.Fatalf("安装失败: %v", err)
	}
	if inst.ID != "demo" || inst.Version != "1.0.0" {
		t.Fatalf("安装结果不对: %+v", inst)
	}
	if _, err := os.Stat(filepath.Join(m.Root(), "demo", "plugin.json")); err != nil {
		t.Fatalf("插件应落在 plugins/<id>/: %v", err)
	}
	if _, ok := st.PluginConfig("demo"); !ok {
		t.Fatal("安装后应写入一条插件配置")
	}

	// 参数与停用状态在升级时要保留。
	if err := m.SetValues(context.Background(), "demo", map[string]string{"token": "keepme"}); err != nil {
		t.Fatalf("保存参数失败: %v", err)
	}
	if err := m.SetEnabled(context.Background(), "demo", false); err != nil {
		t.Fatalf("停用失败: %v", err)
	}

	second := makeZip(t, map[string]string{
		"demo/plugin.json": `{"id":"demo","name":"示例","version":"2.0.0","kind":"repo-container",
			"config":[{"key":"token","type":"password"}]}`,
	})
	if _, err := m.Install(context.Background(), second); err != nil {
		t.Fatalf("升级失败: %v", err)
	}
	cfg, ok := st.PluginConfig("demo")
	if !ok || !cfg.Disabled || cfg.Values["token"] != "keepme" {
		t.Fatalf("升级应保留停用状态与参数，得到 %+v", cfg)
	}
	info, ok := m.Info("demo")
	if !ok || info.Version != "2.0.0" {
		t.Fatalf("版本应更新到 2.0.0，得到 %+v", info)
	}
	if _, err := os.Stat(filepath.Join(m.Root(), "demo.old")); err == nil {
		t.Fatal("升级后不该留下备份目录")
	}
}

func TestManagerInstallBadPackage(t *testing.T) {
	m, _ := newTestManager(t)
	path := makeZip(t, map[string]string{
		"plugin.json": `{"id":"demo","name":"示例","entry":"missing.exe"}`,
	})
	_, err := m.Install(context.Background(), path)
	if err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("entry 不存在应报错，得到 %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(m.Root(), "demo")); statErr == nil {
		t.Fatal("安装失败不该留下插件目录")
	}
	entries, _ := os.ReadDir(m.Root())
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".staging-") {
			t.Fatalf("安装失败不该留下暂存目录: %s", e.Name())
		}
	}
}
