// Package web 内嵌前端页面模板，并提供统一的渲染入口。
package web

import (
	"embed"
	"html/template"
	"io"
	"sync"
)

//go:embed templates/*.html
var assets embed.FS

// Page 是页面模板的渲染数据。
type Page struct {
	// Title 是标签页标题，也用于导出与日志里的产品自称。
	Title string
	// Short 是侧栏商标显示的缩写，如 USN；标题完整名走 Title。
	Short string
	// Version 是本次构建的版本号，页面展示与排错都以此为准。
	Version string
}

var (
	once sync.Once
	tmpl *template.Template
	err  error
)

// Render 把 name 对应的模板渲染到 w。
//
// 模板只在首次调用时解析：解析失败属于构建期问题，不该随请求反复重来。
func Render(w io.Writer, name string, data Page) error {
	once.Do(func() {
		tmpl, err = template.New("page").ParseFS(assets, "templates/*.html")
	})
	if err != nil {
		return err
	}
	return tmpl.ExecuteTemplate(w, name, data)
}
