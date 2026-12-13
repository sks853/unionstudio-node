// 面板的路径选择接口：给本地选择器（浏览这台机器）与远端选择器（上传）
// 提供后端。列目录的实现复用 US 平台的 platform/fspick，USN 只做参数与落盘。
package server

import (
	"crypto/rand"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"unionstudio/platform/fspick"
)

// maxUploadFile 是单个上传文件的上限，与平台侧保持同一个口径。
const maxUploadFile = 2 << 30

// handleFS 列目录：GET /api/fs?path=&mode=file|dir|both&ext=&hidden=&limit=
func (s *Server) handleFS(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := fspick.DefaultLimit
	if v := strings.TrimSpace(q.Get("limit")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 20000 {
			limit = n
		}
	}
	out, err := fspick.List(q.Get("path"), fspick.Options{
		Mode:     q.Get("mode"),
		Ext:      splitCSV(q.Get("ext")),
		Limit:    limit,
		ShowHide: q.Get("hidden") == "1",
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, "fs_list_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// handleFSUpload 收下访问者在「自己这台设备」上挑中的文件，
// 落到 <实例目录>/uploads/<时间戳-随机>/，并把绝对路径回给调用方。
func (s *Server) handleFSUpload(w http.ResponseWriter, r *http.Request) {
	dir := filepath.Join(filepath.Dir(s.st.Path()), "uploads",
		time.Now().Format("20060102-150405")+"-"+randHex(4))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, "upload_dir_failed", err.Error())
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxUploadFile)
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		writeErr(w, http.StatusBadRequest, "upload_failed", err.Error())
		return
	}

	saved := make([]map[string]any, 0, 4)
	for _, fhs := range r.MultipartForm.File["files"] {
		name := filepath.Base(fhs.Filename)
		if name == "" || name == "." || name == string(filepath.Separator) {
			continue
		}
		src, err := fhs.Open()
		if err != nil {
			writeErr(w, http.StatusBadRequest, "upload_failed", err.Error())
			return
		}
		dst := filepath.Join(dir, name)
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			src.Close()
			writeErr(w, http.StatusInternalServerError, "upload_failed", err.Error())
			return
		}
		n, err := io.Copy(out, src)
		src.Close()
		out.Close()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "upload_failed", err.Error())
			return
		}
		saved = append(saved, map[string]any{"name": name, "path": dst, "size": n})
	}
	if len(saved) == 0 {
		writeErr(w, http.StatusBadRequest, "upload_empty", "没有收到文件")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"dir": dir, "files": saved})
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b)
}

func splitCSV(v string) []string {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	out := make([]string, 0, 4)
	for _, p := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ';' || r == ' ' }) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}