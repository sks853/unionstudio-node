// assemble 是 UnionStudioNode 的组装入口：把「US 内核 + router 插件」编译、
// 拼装成一份能直接运行的产品目录。
//
//	go run ./cmd/assemble            # 组装到 dist/
//	go run ./cmd/assemble -run       # 组装完直接拉起
//
// 它替代的正是过去那套手工操作：先把内核编译出来，再把插件编出来，
// 挪到内核认识的 plugins 目录，最后手写一份指向插件的配置。这三步在这里
// 各对应一段代码，版本号从 VERSION 与插件清单里读，不再手抄。
//
// 两个子模块（UnionStudio / UnionStudioPlugin）都以具体提交固定在仓库里，
// 组装只认工作区里的这一份，不会去拉远端最新——「新内核 + 旧插件」这种错配
// 因此在源码层面就不成立。
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// assembly 是 assembly.json 的字段：产品的身份与默认监听。
type assembly struct {
	Product     string `json:"product"`
	AdminListen string `json:"admin_listen"`
	DataPort    int    `json:"data_port"`
	// SharedDir 是插件与共享数据的根（相对实例根），空则用 shared。
	SharedDir string `json:"shared_dir"`
	// PluginID 是组合里挂载的那个插件；Landing 是首页转到的插件路径。
	// 两者都从配置读，换插件只改 assembly.json，不改组装器。
	PluginID string `json:"plugin_id"`
	Landing  string `json:"landing"`
	// Tab 与 Icon 是浏览器标签上的产品名与图标：写进内核配置的 product 段，
	// 内核照抄，组合工程换图标只改 assembly.json。
	Tab  string `json:"tab"`
	Icon string `json:"icon"`
}

// kernelConfig 写出给内核的配置。字段与 platform/config 一一对应，
// 组装工程只填产品身份、监听与插件选择，其余交给内核默认值。
type kernelConfig struct {
	AdminListen string            `json:"admin_listen"`
	Product     productConfig     `json:"product"`
	Log         map[string]any    `json:"log"`
	Download    map[string]any    `json:"download"`
	SharedDir   string            `json:"shared_dir"`
	Update      map[string]any    `json:"update"`
	Plugins     []pluginSelection `json:"plugins"`
}

type productConfig struct {
	Name    string `json:"name,omitempty"`
	Landing string `json:"landing,omitempty"`
	Tab     string `json:"tab,omitempty"`
	Icon    string `json:"icon,omitempty"`
}

type pluginSelection struct {
	ID     string            `json:"id"`
	Values map[string]string `json:"values,omitempty"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "assemble: "+err.Error())
		os.Exit(1)
	}
}

func run() error {
	var (
		out   = flag.String("out", "dist", "产物目录（相对仓库根）")
		doRun = flag.Bool("run", false, "组装完成后拉起产品")
		goBin = flag.String("go", "", "go 可执行文件；留空用 PATH 里的 go")
	)
	flag.Parse()

	root, err := repoRoot()
	if err != nil {
		return err
	}
	ver, err := readTrim(filepath.Join(root, "VERSION"))
	if err != nil {
		return fmt.Errorf("读取 VERSION 失败: %w", err)
	}
	var asm assembly
	raw, err := os.ReadFile(filepath.Join(root, "assembly.json"))
	if err != nil {
		return fmt.Errorf("读取 assembly.json 失败: %w", err)
	}
	if err := json.Unmarshal(raw, &asm); err != nil {
		return fmt.Errorf("assembly.json 不是合法 JSON: %w", err)
	}
	if asm.Product == "" {
		asm.Product = "UnionStudioNode"
	}
	if asm.AdminListen == "" {
		asm.AdminListen = "127.0.0.1:8083"
	}
	if asm.DataPort == 0 {
		asm.DataPort = 8082
	}
	if asm.SharedDir == "" {
		asm.SharedDir = "shared"
	}
	if asm.PluginID == "" {
		asm.PluginID = "router"
	}
	if asm.Landing == "" {
		asm.Landing = "/plugin/" + asm.PluginID + "/"
	}

	usDir := filepath.Join(root, "UnionStudio")
	uspDir := filepath.Join(root, "UnionStudioPlugin")
	if _, err := os.Stat(filepath.Join(usDir, "go.mod")); err != nil {
		return errors.New("UnionStudio 子模块不存在：先执行 git submodule update --init --recursive")
	}
	pluginDir := filepath.Join(uspDir, "plugins", asm.PluginID)
	pluginVersion, err := pluginVersionOf(pluginDir)
	if err != nil {
		return err
	}
	// 组合版本与插件版本必须同步：两者不一致时，用户看到的「产品版本」
	// 与插件自报的版本会各说各话，排障时没有可信口径。
	if pluginVersion != ver {
		return fmt.Errorf("版本不一致：VERSION=%s，插件=%s（先同步再组装）", ver, pluginVersion)
	}

	dist := asm2abs(root, *out)
	binDir := filepath.Join(dist, "bin")
	pluginOut := filepath.Join(dist, asm.SharedDir, "plugins", asm.PluginID)
	// 组装产物由本程序独占：重跑前先清掉上一轮的二进制与插件目录，
	// 否则插件改名、或者产物里多出一个旧文件，都会悄悄留到下一次运行。
	// dist 下的运行期数据（data/logs/downloads）不在此列，不动。
	if err := os.RemoveAll(binDir); err != nil {
		return err
	}
	if err := os.RemoveAll(pluginOut); err != nil {
		return err
	}
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(pluginOut, 0o755); err != nil {
		return err
	}

	usCommit := gitRev(usDir)
	uspCommit := gitRev(uspDir)
	fmt.Printf("组装 UnionStudioNode %s\n  US  %s\n  USP %s\n", ver, usCommit, uspCommit)
	// 子模块钉的是某个提交，落后了也不该拦住组装（发行版可能就要钉着），
	// 但必须当场说出来：不然「组装出来还是老内核」要等到出问题才发现。
	if peer, head := kernelLag(root, usDir); peer != "" {
		fmt.Printf("  提示：内核停在 %s，%s 已经到 %s；要跟最新就 fetch 后 checkout 再组装\n", usCommit, peer, head)
	}

	// 1. 内核：版本与提交号注入二进制，状态页与接口都能溯源。
	kernel := filepath.Join(binDir, "unionstudio"+exeSuffix())
	builtAt := time.Now().UTC().Format(time.RFC3339)
	ldflags := fmt.Sprintf("-s -w -X main.version=%s -X main.commit=%s -X main.buildTime=%s",
		ver, usCommit, builtAt)
	if err := goRun(*goBin, usDir, "build", "-trimpath", "-buildvcs=false",
		"-ldflags", ldflags, "-o", kernel, "./cmd/unionstudio"); err != nil {
		return fmt.Errorf("编译内核失败: %w", err)
	}
	fmt.Println("  内核 → " + kernel)

	// 2. 构建工具：插件不能自编，必须借内核的 usbuild。
	// 版本与提交号一并注入——产物里带一个自称 dev 的工具，出问题时没法溯源。
	usbuild := filepath.Join(binDir, "usbuild"+exeSuffix())
	usbuildLDFlags := fmt.Sprintf("-s -w -X main.version=%s -X main.commit=%s", ver, usCommit)
	if err := goRun(*goBin, usDir, "build", "-trimpath", "-buildvcs=false",
		"-ldflags", usbuildLDFlags, "-o", usbuild, "./cmd/usbuild"); err != nil {
		return fmt.Errorf("编译 usbuild 失败: %w", err)
	}

	// 3. 插件：交给 usbuild，产物是核对过的插件目录（清单 + exe + 页面）。
	if err := goRun(usbuild, usDir, "-dir", pluginDir, "-out", pluginOut); err != nil {
		return fmt.Errorf("构建 %s 插件失败: %w", asm.PluginID, err)
	}
	fmt.Println("  插件 → " + pluginOut)

	// 4. 配置：产品名、首页、监听、插件选择一次写全，不再手工改。
	cfg := kernelConfig{
		AdminListen: asm.AdminListen,
		Product:     productConfig{Name: asm.Product, Landing: asm.Landing, Tab: asm.Tab, Icon: asm.Icon},
		// 日志没有总开关，只按级别记录：默认只留 error，error 及以上永远落盘。
		Log:       map[string]any{"dir": "logs", "max_size_mb": 20, "keep_days": 7, "level": "error"},
		Download:  map[string]any{"dir": "downloads", "parallel": 2},
		SharedDir: asm.SharedDir,
		Update:    map[string]any{"feed_url": "", "channel": "stable", "auto_check": false, "check_interval_hours": 24},
		Plugins: []pluginSelection{{
			ID:     asm.PluginID,
			Values: map[string]string{"port_data": fmt.Sprint(asm.DataPort)},
		}},
	}
	cfgRaw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dist, "config.json"), append(cfgRaw, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Println("  配置 → " + filepath.Join(dist, "config.json"))

	// 5. 溯源清单：组装时用的是哪两个提交，写进产物里。
	trace := map[string]any{
		"product": asm.Product, "version": ver,
		"unionstudio": usCommit, "unionstudio_plugin": uspCommit,
		"built_at": time.Now().Format(time.RFC3339),
	}
	traceRaw, _ := json.MarshalIndent(trace, "", "  ")
	_ = os.WriteFile(filepath.Join(dist, "assembly.json"), append(traceRaw, '\n'), 0o644)
	_ = os.WriteFile(filepath.Join(dist, "VERSION"), []byte(ver+"\n"), 0o644)

	if !*doRun {
		fmt.Printf("完成：%s\n", dist)
		return nil
	}
	fmt.Println("启动 " + kernel)
	cmd := exec.Command(kernel, "-config", filepath.Join(dist, "config.json"))
	cmd.Dir = dist
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// repoRoot 从当前目录向上找 VERSION + go.mod，兼容在子目录里执行。
func repoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for i := 0; i < 6; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			if _, err := os.Stat(filepath.Join(dir, "VERSION")); err == nil {
				return dir, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", errors.New("找不到仓库根（需要同时存在 go.mod 与 VERSION）")
}

// exeSuffix 让产物名跟目标平台一致：组装器自己也可能在非 Windows 上跑。
func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

func asm2abs(root, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(root, p)
}

func readTrim(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

func pluginVersionOf(dir string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "plugin.json"))
	if err != nil {
		return "", fmt.Errorf("读取插件清单失败: %w", err)
	}
	var mf struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &mf); err != nil {
		return "", fmt.Errorf("插件清单不是合法 JSON: %w", err)
	}
	return strings.TrimSpace(mf.Version), nil
}

// gitRev 取子模块当前提交的短哈希；拿不到（例如脱壳的目录）时返回 unknown，
// 组装照常继续——溯源信息缺失不该挡住构建。
func gitRev(dir string) string {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}

// kernelLag 在本地另有一份内核仓库（默认同级目录 UnionStudio）时，看子模块是不是
// 停在了它的旧提交上。返回那份仓库的路径与新提交；不落后或者根本没这份仓库时返回空。
func kernelLag(root, usDir string) (string, string) {
	peer := filepath.Clean(filepath.Join(root, "..", "UnionStudio"))
	if _, err := os.Stat(filepath.Join(peer, "go.mod")); err != nil {
		return "", ""
	}
	sub, head := gitRev(usDir), gitRev(peer)
	if sub == "unknown" || head == "unknown" || sub == head {
		return "", ""
	}
	// 只有当那份仓库确实包含子模块这个提交时，才能说是子模块落后了。
	if err := exec.Command("git", "-C", peer, "cat-file", "-e", sub+"^{commit}").Run(); err != nil {
		return "", ""
	}
	return peer, head
}

// goRun 执行一条命令并把输出接到当前进程，失败时把最后几行带进错误信息。
func goRun(bin, dir string, args ...string) error {
	if bin == "" {
		bin = "go"
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	out, err := cmd.CombinedOutput()
	if err != nil {
		tail := string(out)
		if len(tail) > 2000 {
			tail = tail[len(tail)-2000:]
		}
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(tail))
	}
	return nil
}
