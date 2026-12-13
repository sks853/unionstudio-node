// 设置页：USN 只声明「数据 + schema + 保存回调」，页面 HTML、布局与
// 「改动即保存」的交互都在平台 web 包里，本文件不重复模板与保存脚本。
package server

import (
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	pweb "unionstudio/platform/web"
	"unionstudionode/internal/store"
)

// settingsPage 组装一份设置页描述。每次渲染都重新组装：字段值必须反映
// 当前配置，缓存一份等于给页面看旧数据。
func (s *Server) settingsPage() *pweb.SettingsPage {
	cfg := s.st.Snapshot()
	listenHost, listenPort := splitHostPort(cfg.Listen)

	return &pweb.SettingsPage{
		Save: s.saveSetting,
		Sections: []pweb.Section{
			{
				ID:       "console",
				TitleKey: "平台",
				Column:   0,
				Fields: []pweb.Field{{
					Key:      "admin_listen",
					LabelKey: "控制台地址",
					Kind:     pweb.KindText,
					Value:    s.adminAddr(),
				}},
				Actions: []pweb.Field{
					{LabelKey: "导出配置", URL: "/api/config/export", Method: http.MethodGet, Style: "ghost", Navigate: true},
					{LabelKey: "导入配置", URL: "/api/config/import", Method: http.MethodPost, Style: "ghost", Import: true, ConfirmKey: "导入会替换当前配置（凭据保持不变），继续？"},
					{LabelKey: "重启", URL: "/api/restart", Method: http.MethodPost, Style: "ghost", ConfirmKey: "确认重启"},
					{LabelKey: "停止", URL: "/api/stop", Method: http.MethodPost, Style: "godanger", ConfirmKey: "确认停止？"},
				},
			},
			{
				ID:       "listen",
				TitleKey: "对外服务",
				Column:   0,
				Fields: []pweb.Field{
					{Key: "enabled", LabelKey: "对外监听", Kind: pweb.KindSwitch, Checked: s.currentAddr() != ""},
					{Key: "host", LabelKey: "地址", Kind: pweb.KindText, Value: listenHost},
					{Key: "port", LabelKey: "端口", Kind: pweb.KindNumber, Value: listenPort, Min: 1, Max: 65535, Step: 1},
				},
				Actions: []pweb.Field{
					{LabelKey: "恢复默认", URL: "/api/listen/reset", Method: http.MethodPost, Style: "ghost"},
				},
			},
			{
				ID:       "core",
				TitleKey: "调度",
				Column:   0,
				Fields: []pweb.Field{
					{Key: "queue_timeout_sec", LabelKey: "排队超时（秒）", Kind: pweb.KindNumber, Value: strconv.Itoa(cfg.QueueTimeoutSec), Min: 1, Max: 3600, Step: 1},
					{Key: "probe_interval_sec", LabelKey: "探活间隔（秒）", Kind: pweb.KindNumber, Value: strconv.Itoa(cfg.ProbeIntervalSec), Min: 1, Max: 3600, Step: 1},
				},
			},
			{
				ID:       "journal",
				TitleKey: "请求日志",
				Column:   1,
				Fields: []pweb.Field{
					{Key: "enabled", LabelKey: "启用日志", Kind: pweb.KindSwitch, Checked: cfg.Log.Enabled},
					{Key: "dir", LabelKey: "日志目录", Kind: pweb.KindPath, Value: s.absLogDir(cfg.Log.Dir)},
					{Key: "max_body_kb", LabelKey: "单条正文上限（KB）", Kind: pweb.KindNumber, Value: strconv.Itoa(cfg.Log.MaxBody() / 1024), Min: 0, Step: 1, HintKey: "0 = 不截断"},
					{Key: "keep_days", LabelKey: "保留天数", Kind: pweb.KindNumber, Value: strconv.Itoa(cfg.Log.KeepDays), Min: 0, Step: 1, HintKey: "0 = 不清理"},
				},
			},
			{
				ID:       "recent",
				TitleKey: "近期记录",
				Column:   1,
				Fields: []pweb.Field{
					{Key: "enabled", LabelKey: "最近请求面板", Kind: pweb.KindSwitch, Checked: cfg.Recent.Enabled},
					{Key: "limit", LabelKey: "保留条数（0=默认滚动）", Kind: pweb.KindNumber, Value: strconv.Itoa(cfg.Recent.Limit), Min: 0, Step: 1},
				},
			},
		},
	}
}

// saveSetting 是设置页唯一的写入口：一次只写一个区块里改动过的字段。
func (s *Server) saveSetting(section string, changes map[string]any) error {
	switch section {
	case "console":
		return s.saveAdminListen(changes)
	case "listen":
		return s.saveListenSection(changes)
	case "core":
		return s.saveCore(changes)
	case "journal":
		return s.saveJournal(changes)
	case "recent":
		return s.saveRecent(changes)
	default:
		return fmt.Errorf("未知设置区块: %s", section)
	}
}

// saveAdminListen 切面板地址：先在新地址上起监听，成了才落盘；
// 绑不上或配置校验不过，旧监听与配置都保持原样。
func (s *Server) saveAdminListen(changes map[string]any) error {
	addr := strings.TrimSpace(pweb.AsString(changes["admin_listen"]))
	if addr == "" {
		return fmt.Errorf("控制台地址不能为空")
	}
	cur := s.st.Snapshot()
	prevAdmin := s.adminAddr()
	adminChanged := addr != prevAdmin
	cur.AdminListen = addr
	if sameBind(cur.Listen, cur.AdminListen) {
		return fmt.Errorf("对外服务与面板不能使用同一个地址（%s），面板需要独立端口", addr)
	}
	if adminChanged {
		if err := s.swapAdmin(addr); err != nil {
			return fmt.Errorf("无法监听 %s：%v", addr, err)
		}
	}
	if err := s.st.Replace(cur); err != nil {
		if adminChanged && prevAdmin != "" && s.adminAddr() != prevAdmin {
			_ = s.swapAdmin(prevAdmin)
		}
		return err
	}
	return nil
}

// saveListenSection 处理对外监听的开关与地址端口：开关走 Pause/Resume，
// 地址端口走 swapListen 与落盘；对外服务停着时只改配置，不顺手打开。
func (s *Server) saveListenSection(changes map[string]any) error {
	cur := s.st.Snapshot()
	prevAddr := s.currentAddr()

	if v, ok := changes["enabled"]; ok {
		if pweb.AsBool(v) {
			if _, err := s.ResumeService(); err != nil {
				return err
			}
		} else {
			if err := s.PauseService(); err != nil {
				return err
			}
		}
	}

	nextAddr := cur.Listen
	addrChanged := false
	if v, ok := changes["host"]; ok {
		host := strings.TrimSpace(pweb.AsString(v))
		portStr := strings.TrimSpace(pweb.AsString(changes["port"]))
		if host == "" {
			return fmt.Errorf("地址不能为空")
		}
		if portStr == "" {
			portStr = splitPort(cur.Listen)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return fmt.Errorf("端口需在 1..65535 之间")
		}
		nextAddr = net.JoinHostPort(host, strconv.Itoa(port))
	} else if v, ok := changes["port"]; ok {
		port, err := strconv.Atoi(strings.TrimSpace(pweb.AsString(v)))
		if err != nil || port < 1 || port > 65535 {
			return fmt.Errorf("端口需在 1..65535 之间")
		}
		nextAddr = net.JoinHostPort(splitHost(cur.Listen), strconv.Itoa(port))
	}

	// 开关可能在这一步已经把服务停掉：停着时改地址只写配置，不顺手把它打开。
	running := s.currentAddr() != ""
	if nextAddr != cur.Listen {
		if sameBind(nextAddr, s.adminAddr()) {
			return fmt.Errorf("对外服务不能与面板使用同一地址（%s），面板需要独立端口", s.adminAddr())
		}
		addrChanged = true
		cur.Listen = nextAddr
		if running {
			if err := s.swapListen(nextAddr); err != nil {
				return fmt.Errorf("无法监听 %s：%v", nextAddr, err)
			}
		}
	}

	// 开关是运行态：停/开只动监听，不写配置——写了反而会被「配置变更后重新同步
	// 监听」的回调当成外部改动，把刚停掉的服务又拉起来。只有地址端口变了才落盘。
	if !addrChanged {
		return nil
	}

	if err := s.st.Replace(cur); err != nil {
		if addrChanged && prevAddr != "" && s.currentAddr() != prevAddr {
			_ = s.swapListen(prevAddr)
		}
		return err
	}
	return nil
}

// saveCore 写调度参数：排队超时与探活间隔。
func (s *Server) saveCore(changes map[string]any) error {
	cur := s.st.Snapshot()
	if v, ok := changes["queue_timeout_sec"]; ok {
		n := pweb.AsInt(v, 0)
		if n < 1 || n > 3600 {
			return fmt.Errorf("queue_timeout_sec 必须在 1..3600 之间，当前 %d", n)
		}
		cur.QueueTimeoutSec = n
	}
	if v, ok := changes["probe_interval_sec"]; ok {
		n := pweb.AsInt(v, 0)
		if n < 1 || n > 3600 {
			return fmt.Errorf("probe_interval_sec 必须在 1..3600 之间，当前 %d", n)
		}
		cur.ProbeIntervalSec = n
	}
	return s.st.Replace(cur)
}

// saveJournal 写请求日志参数；落盘后立刻热应用到 journal 实例。
// journal 是请求级审计日志，与平台运行日志（logx）分开存储、互不并入。
func (s *Server) saveJournal(changes map[string]any) error {
	cur := s.st.Snapshot()
	if v, ok := changes["enabled"]; ok {
		cur.Log.Enabled = pweb.AsBool(v)
	}
	if v, ok := changes["dir"]; ok {
		dir := strings.TrimSpace(pweb.AsString(v))
		if dir == "" {
			return fmt.Errorf("日志目录不能为空")
		}
		cur.Log.Dir = dir
	}
	if v, ok := changes["max_body_kb"]; ok {
		kb := pweb.AsInt(v, 0)
		if kb < 0 {
			return fmt.Errorf("单条正文上限不能为负")
		}
		bytes := kb * 1024
		cur.Log.MaxBodyBytes = &bytes
	}
	if v, ok := changes["keep_days"]; ok {
		d := pweb.AsInt(v, 0)
		if d < 0 {
			return fmt.Errorf("保留天数不能为负")
		}
		cur.Log.KeepDays = d
	}
	if err := s.st.Replace(cur); err != nil {
		return err
	}
	next := s.st.Snapshot()
	s.jr.Configure(next.Log.Enabled, next.Log.Dir, next.Log.MaxBody(), next.Log.KeepDays)
	return nil
}

// saveRecent 写「最近请求」面板参数。
func (s *Server) saveRecent(changes map[string]any) error {
	cur := s.st.Snapshot()
	if v, ok := changes["enabled"]; ok {
		cur.Recent.Enabled = pweb.AsBool(v)
	}
	if v, ok := changes["limit"]; ok {
		n := pweb.AsInt(v, 0)
		if n < 0 || n > store.MaxRecentLimit {
			return fmt.Errorf("recent.limit 必须在 0..%d 之间，当前 %d", store.MaxRecentLimit, n)
		}
		cur.Recent.Limit = n
	}
	return s.st.Replace(cur)
}

// handleListenReset 把对外监听恢复成默认地址，仍走 swap + 落盘。
func (s *Server) handleListenReset(w http.ResponseWriter, r *http.Request) {
	if s.ls == nil {
		writeErr(w, http.StatusNotImplemented, "listen_unsupported", "当前进程未启用监听控制")
		return
	}
	cur := s.st.Snapshot()
	prev := s.currentAddr()
	next := store.DefaultListen
	// 面板占了默认端口时顺延一位，别把面板顶掉。
	if sameBind(next, s.adminAddr()) {
		next = shiftPort(next, 1)
	}
	if prev != "" {
		if err := s.swapListen(next); err != nil {
			writeErr(w, http.StatusConflict, "listen_failed", "无法监听 "+next+"："+err.Error())
			return
		}
	}
	cur.Listen = next
	if err := s.st.Replace(cur); err != nil {
		if prev != "" && s.currentAddr() != prev {
			_ = s.swapListen(prev)
		}
		writeErr(w, http.StatusBadRequest, "invalid_config", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "listen": s.currentAddr(), "saved": next})
}

// absLogDir 把配置里的相对日志目录解析成实例根下的绝对路径：
// 界面上只显示「文件到底落在哪」，不让人对着一个 logs 猜。
func (s *Server) absLogDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		dir = "logs"
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(filepath.Dir(s.st.Path()), dir)
	}
	return filepath.Clean(dir)
}

// splitHostPort 拆 host:port；拆不出来时整串按 host 返回。
func splitHostPort(addr string) (string, string) {
	host, port, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return strings.TrimSpace(addr), ""
	}
	return host, port
}

func splitHost(addr string) string {
	h, _ := splitHostPort(addr)
	return h
}

func splitPort(addr string) string {
	_, p := splitHostPort(addr)
	return p
}
