// Package web 把 UnionStudioNode 的页面挂到 US 平台骨架上。
//
// 壳子、导航、主题、语言、i18n、下载中心都来自 unionstudio/platform/web：
// 这里只提供三个页面片段、一份业务脚本与一份业务样式，外加 USN 自己的文案。
// 因此 USN 与 US 的侧栏、图标、皮肤、设置页排版必然一致——它们是同一份模板。
package web

import (
	"embed"
	"encoding/json"
	"fmt"
	"net/http"

	pweb "unionstudio/platform/web"
)

//go:embed templates
var assets embed.FS

// Product 是产品自称：页面标题、侧栏品牌、日志都用它。
const Product = "UnionStudioNode"

// UI 是一份已解析好的平台渲染器，进程内构造一次复用到底。
type UI struct {
	r       *pweb.Renderer
	version string
}

// New 解析页面片段、合并 USN 文案，并把业务脚本与样式登记进壳子。
func New(version string) (*UI, error) {
	r, err := pweb.New([]pweb.Page{
		// 三个页面都走平台的槽位：导航位置、文案键、图标与 US 完全一致。
		{ID: pweb.PageOverview, LabelKey: "nav.overview", Order: 10, Template: "overview.html", FS: assets, Prefix: "templates/pages"},
		{ID: pweb.PageSettings, LabelKey: "nav.settings", Order: 60, Template: "settings.html", FS: assets, Prefix: "templates/pages"},
		{ID: pweb.PagePlugins, LabelKey: "nav.plugins", Order: 90, Template: "plugins.html", FS: assets, Prefix: "templates/pages"},
	})
	if err != nil {
		return nil, err
	}

	raw, err := assets.ReadFile("templates/usn-i18n.json")
	if err != nil {
		return nil, fmt.Errorf("读取 USN 文案失败: %w", err)
	}
	var dict map[string]map[string]string
	if err := json.Unmarshal(raw, &dict); err != nil {
		return nil, fmt.Errorf("解析 USN 文案失败: %w", err)
	}
	r.MergeDict(dict)

	r.RegisterAsset("usn.css", assets, "templates/assets/usn.css")
	r.RegisterAsset("usn.js", assets, "templates/assets/usn.js")
	r.RegisterStyle("/assets/usn.css")
	r.RegisterScript("/assets/usn.js")
	return &UI{r: r, version: version}, nil
}

// Handler 返回面板三个页面与静态资源的路由。
// 页面地址与 US 一致：/（面板）、/p/settings、/p/plugins。
func (u *UI) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /assets/{name}", u.handleAsset)
	mux.HandleFunc("GET /p/settings", u.page(pweb.PageSettings))
	mux.HandleFunc("GET /p/plugins", u.page(pweb.PagePlugins))
	mux.HandleFunc("GET /", u.page(pweb.PageOverview))
	return mux
}

func (u *UI) page(id string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 只有根路径算面板；/p/settings/ 之类的多余路径直接 404。
		if id == pweb.PageOverview && r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		lang := pweb.ResolveLang(r.URL.Query().Get("lang"), r.Header.Get("Accept-Language"), u.r.Langs())
		// 先渲染到内存再写响应：模板出错时还能给出 500，而不是吐半页再补错误。
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if err := u.r.Render(w, pweb.Request{
			PageID:        id,
			Lang:          lang,
			Product:       Product,
			Version:       u.version,
			Title:         u.r.T(lang, "nav."+id),
			HideDownloads: true, // USN 没有下载能力，壳子连入口带浮层都不渲染
		}); err != nil {
			http.Error(w, "页面渲染失败", http.StatusInternalServerError)
		}
	}
}

func (u *UI) handleAsset(w http.ResponseWriter, r *http.Request) {
	body, ctype, ok := u.r.Asset(r.PathValue("name"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(body)
}