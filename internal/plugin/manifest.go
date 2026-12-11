// Package plugin 实现插件框架：清单解析、一次性进程调用、宿主能力与状态管理。
//
// 协议以引擎侧 docs/plugin-api.md 为唯一契约：一次调用起一个进程，
// stdin 写一行 JSON 请求，stdout 读一行 JSON 响应，插件中途可以用
// 「带 host 字段的行」回调宿主。本包只负责把这份契约落到 US 这一侧，
// 不定义任何新的帧格式。
package plugin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// 协议常量与包内上限，取值全部来自 plugin-api.md，不在这里另立标准。
const (
	// ManifestFile 是包内清单的唯一文件名。
	ManifestFile = "plugin.json"
	// ProtocolVersion 是平台发给插件的请求帧版本（请求帧的 v）。
	ProtocolVersion = 1
	// HostProtocol 是插件回调宿主时的帧版本（宿主帧的 v）。
	HostProtocol = 1

	// maxManifestBytes 是清单大小上限。
	maxManifestBytes = 1 << 20
	// defaultTimeout / minTimeout / maxTimeout 对应 timeout_sec 的缺省与夹取区间。
	defaultTimeout = 30 * time.Second
	minTimeout     = 1 * time.Second
	maxTimeout     = 600 * time.Second

	// KindSource 是一个可调用的来源，要起进程。
	KindSource = "repo-source"
	// KindContainer 只代表一个页面，只读清单不起进程。
	KindContainer = "repo-container"
	// KindApp 是预留形态，本期不落地。
	KindApp = "app"

	// ModeDeclarative 是清单驱动的声明式界面，本期唯一真正加载的形态。
	ModeDeclarative = "declarative"
	// ModeCustom 是自带界面的插件，本期能装但不加载。
	ModeCustom = "custom"

	// DefaultContainer / DefaultLayout 是清单留空时的归属与页面。
	DefaultContainer = "hub"
	DefaultLayout    = "hub"
)

// 参数控件类型，未知类型一律按 text 处理。
const (
	FieldText     = "text"
	FieldPassword = "password"
	FieldNumber   = "number"
	FieldBool     = "bool"
	FieldSelect   = "select"
)

// Option 是 select 控件的一个候选项。
type Option struct {
	Value string `json:"value"`
	Label string `json:"label,omitempty"`
}

// Field 是清单 config 里的一项参数，平台上渲染成一个控件。
// 平台不认识它的语义，只负责收集值并以环境变量传给进程。
type Field struct {
	Key         string   `json:"key"`
	Label       string   `json:"label,omitempty"`
	Type        string   `json:"type,omitempty"`
	Placeholder string   `json:"placeholder,omitempty"`
	Hint        string   `json:"hint,omitempty"`
	Default     string   `json:"default,omitempty"`
	Required    bool     `json:"required,omitempty"`
	Options     []Option `json:"options,omitempty"`
}

// Credential 判断这一项是不是凭据：界面上打码显示，日志里打码落盘。
// 判据与协议里 log.write 的字段名清单保持一致。
func (f Field) Credential() bool { return CredentialKey(f.Key) }

// UISection 是清单的 ui 段，决定这一项挂在哪个页面、用哪种渲染方式。
type UISection struct {
	Mode   string `json:"mode"`
	Layout string `json:"layout"`
}

// Manifest 是 plugin.json 解析并归一化之后的结果。
type Manifest struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	Version      string    `json:"version"`
	Description  string    `json:"description"`
	Kind         string    `json:"kind"`
	Container    string    `json:"container"`
	UI           UISection `json:"ui"`
	Entry        string    `json:"entry"`
	Args         []string  `json:"args"`
	TimeoutSec   int       `json:"timeout_sec"`
	Capabilities []string  `json:"capabilities"`
	Config       []Field   `json:"config"`
}

// Timeout 返回单次调用超时。normalize 已经夹过区间，这里再兜一次底，
// 免得有人手工构造 Manifest 绕过解析。
func (m *Manifest) Timeout() time.Duration {
	if m == nil {
		return defaultTimeout
	}
	sec := m.TimeoutSec
	if sec < int(minTimeout/time.Second) {
		sec = int(defaultTimeout / time.Second)
	}
	if sec > int(maxTimeout/time.Second) {
		sec = int(maxTimeout / time.Second)
	}
	return time.Duration(sec) * time.Second
}

// HasCapability 判断清单里是否声明了某个能力，比较前归一为小写。
func (m *Manifest) HasCapability(name string) bool {
	name = normalizeCap(name)
	if name == "" {
		return false
	}
	for _, c := range m.Capabilities {
		if c == name {
			return true
		}
	}
	return false
}

// Field 按 key 找参数项，找不到返回 false。
func (m *Manifest) Field(key string) (Field, bool) {
	for _, f := range m.Config {
		if f.Key == key {
			return f, true
		}
	}
	return Field{}, false
}

// LoadManifest 读取并校验一个插件目录里的清单。
//
// 清单不存在返回 os.ErrNotExist（调用方据此跳过该目录），
// 其余情况返回带结论的错误，原样进界面的「未加载原因」。
func LoadManifest(dir string) (*Manifest, error) {
	path := filepath.Join(dir, ManifestFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(raw) > maxManifestBytes {
		return nil, fmt.Errorf("%s 超过 %d 字节上限", ManifestFile, maxManifestBytes)
	}
	m, err := ParseManifest(raw)
	if err != nil {
		return nil, err
	}
	if err := checkEntry(dir, m); err != nil {
		return nil, err
	}
	return m, nil
}

// ParseManifest 解析清单正文并做归一化与校验，不碰文件系统。
func ParseManifest(raw []byte) (*Manifest, error) {
	raw = stripBOM(raw)
	m := &Manifest{}
	if err := json.Unmarshal(raw, m); err != nil {
		return nil, fmt.Errorf("清单不是合法 JSON: %w", err)
	}
	if err := normalizeManifest(m); err != nil {
		return nil, err
	}
	return m, nil
}

// stripBOM 去掉 UTF-8 BOM：Windows 记事本另存的 JSON 会带 BOM，
// 直接 Unmarshal 会报「invalid character 'ï'」，看起来像清单写坏了。
func stripBOM(raw []byte) []byte {
	return bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
}

func normalizeManifest(m *Manifest) error {
	m.ID = strings.TrimSpace(m.ID)
	if !validID(m.ID) {
		return fmt.Errorf("id 只能由字母、数字、_ 或 - 组成，长度 1..64，当前 %q", m.ID)
	}
	m.Name = strings.TrimSpace(m.Name)
	if m.Name == "" {
		return errors.New("name 不能为空")
	}
	m.Version = strings.TrimSpace(m.Version)
	m.Description = strings.TrimSpace(m.Description)

	m.Kind = strings.ToLower(strings.TrimSpace(m.Kind))
	if m.Kind == "" {
		m.Kind = KindSource
	}
	switch m.Kind {
	case KindSource, KindContainer, KindApp:
	default:
		return fmt.Errorf("kind 只能是 %s / %s / %s，当前 %q", KindContainer, KindSource, KindApp, m.Kind)
	}

	m.Container = strings.ToLower(strings.TrimSpace(m.Container))
	if m.Container == "" {
		m.Container = DefaultContainer
	}

	// ui.mode 只有 custom 是显式可选值，其余（含拼错）按缺省的声明式处理：
	// 协议只承诺「custom 能装但本期不加载」，没承诺未知值要拒绝。
	m.UI.Mode = strings.ToLower(strings.TrimSpace(m.UI.Mode))
	if m.UI.Mode != ModeCustom {
		m.UI.Mode = ModeDeclarative
	}
	m.UI.Layout = strings.TrimSpace(m.UI.Layout)
	if m.UI.Layout == "" {
		m.UI.Layout = DefaultLayout
	}

	m.Entry = strings.TrimSpace(m.Entry)
	if m.Entry == "" {
		if m.Kind != KindContainer {
			return fmt.Errorf("kind=%s 时 entry 必填", m.Kind)
		}
	} else if !safeRelPath(m.Entry) {
		return fmt.Errorf("entry 必须是包内相对路径，不能是绝对路径或含 .. 段: %q", m.Entry)
	}

	args := make([]string, 0, len(m.Args))
	for _, a := range m.Args {
		if a == "" {
			continue // 空项丢弃，免得进程收到一个空参数
		}
		args = append(args, a)
	}
	m.Args = args

	if m.TimeoutSec <= 0 {
		m.TimeoutSec = int(defaultTimeout / time.Second)
	}
	if m.TimeoutSec < int(minTimeout/time.Second) {
		m.TimeoutSec = int(minTimeout / time.Second)
	}
	if m.TimeoutSec > int(maxTimeout/time.Second) {
		m.TimeoutSec = int(maxTimeout / time.Second)
	}

	m.Capabilities = normalizeCaps(m.Capabilities)
	m.Config = normalizeFields(m.Config)
	return nil
}

// checkEntry 确认 entry 在包内真实存在，避免「装上了但起不来」只在调用时才暴露。
func checkEntry(dir string, m *Manifest) error {
	if m.Entry == "" {
		return nil
	}
	info, err := os.Stat(filepath.Join(dir, filepath.FromSlash(m.Entry)))
	if err != nil {
		return fmt.Errorf("entry 指向的文件不存在: %s", m.Entry)
	}
	if info.IsDir() {
		return fmt.Errorf("entry 指向的是目录而不是可执行文件: %s", m.Entry)
	}
	return nil
}

func normalizeFields(in []Field) []Field {
	out := make([]Field, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, f := range in {
		f.Key = strings.TrimSpace(f.Key)
		// 空键、非法键、重复键直接丢弃：它们没法变成合法的环境变量名。
		if !validKey(f.Key) || seen[f.Key] {
			continue
		}
		seen[f.Key] = true

		f.Type = strings.ToLower(strings.TrimSpace(f.Type))
		switch f.Type {
		case FieldText, FieldPassword, FieldNumber, FieldBool, FieldSelect:
		default:
			f.Type = FieldText
		}
		f.Options = normalizeOptions(f.Options)
		if f.Type == FieldSelect && len(f.Options) == 0 {
			f.Type = FieldText // 没有选项就没有可选项，退回文本输入
		}
		f.Label = strings.TrimSpace(f.Label)
		if f.Label == "" {
			f.Label = f.Key
		}
		f.Placeholder = strings.TrimSpace(f.Placeholder)
		f.Default = strings.TrimSpace(f.Default)
		out = append(out, f)
	}
	return out
}

func normalizeOptions(in []Option) []Option {
	out := make([]Option, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, o := range in {
		o.Value = strings.TrimSpace(o.Value)
		if o.Value == "" || seen[o.Value] {
			continue
		}
		seen[o.Value] = true
		o.Label = strings.TrimSpace(o.Label)
		if o.Label == "" {
			o.Label = o.Value
		}
		out = append(out, o)
	}
	return out
}

func normalizeCaps(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, c := range in {
		c = normalizeCap(c)
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out
}

func normalizeCap(c string) string {
	return strings.ToLower(strings.TrimSpace(c))
}

// validID 校验插件 id：仅字母、数字、_、-，1..64 字符。
func validID(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

// validKey 校验参数名：小写字母、数字、_。它同时是环境变量名的一部分。
func validKey(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_':
		default:
			return false
		}
	}
	return true
}

// safeRelPath 判断一段路径是否是可接受的包内相对路径：
// 不能是绝对路径、不能带盘符、不能有 .. 段。
func safeRelPath(p string) bool {
	if p == "" || strings.ContainsRune(p, 0) {
		return false
	}
	if filepath.IsAbs(p) || filepath.VolumeName(p) != "" {
		return false
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, "\\") {
		return false
	}
	for _, seg := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return false
		}
	}
	return true
}
