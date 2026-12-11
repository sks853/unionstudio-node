package plugin

import (
	"archive/zip"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// 包内上限，与协议第 1.1 节一致。
const (
	maxPackageFiles = 2000
	maxExtractBytes = 512 << 20
)

// PackageFile 是包内一个待解压的文件。
type PackageFile struct {
	Name string // 相对清单所在目录的路径，用 / 分隔
	Size int64
	z    *zip.File
}

// Package 是一个待安装的插件包：清单，加上清单目录下的全部文件。
type Package struct {
	Manifest *Manifest
	Prefix   string // 清单所在目录（带结尾 /），清单在根目录时为空
	Files    []PackageFile
}

// ReadPackage 在 zip 里找层级最浅的 plugin.json，只认它所在目录下的内容。
//
// 清单在外层多套一层目录也允许，这正是「取层级最浅的那份」要解决的问题；
// 同层有多份清单时按名字排序取第一份，保证同样的包每次装出同样的结果。
func ReadPackage(zr *zip.Reader) (*Package, error) {
	var manifests []*zip.File
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		name := normZipName(f.Name)
		if ignorable(name) {
			continue
		}
		if strings.EqualFold(path.Base(name), ManifestFile) {
			manifests = append(manifests, f)
		}
	}
	if len(manifests) == 0 {
		return nil, fmt.Errorf("包里没有 %s", ManifestFile)
	}
	sort.SliceStable(manifests, func(i, j int) bool {
		ni, nj := normZipName(manifests[i].Name), normZipName(manifests[j].Name)
		di, dj := strings.Count(ni, "/"), strings.Count(nj, "/")
		if di != dj {
			return di < dj
		}
		return ni < nj
	})
	mf := manifests[0]
	if mf.UncompressedSize64 > maxManifestBytes {
		return nil, fmt.Errorf("%s 超过 %d 字节上限", ManifestFile, maxManifestBytes)
	}
	raw, err := readEntry(mf, maxManifestBytes)
	if err != nil {
		return nil, fmt.Errorf("读取 %s 失败: %w", ManifestFile, err)
	}
	m, err := ParseManifest(raw)
	if err != nil {
		return nil, err
	}

	name := normZipName(mf.Name)
	prefix := ""
	if dir := path.Dir(name); dir != "." && dir != "/" {
		prefix = dir + "/"
	}

	pkg := &Package{Manifest: m, Prefix: prefix}
	var total int64
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		nm := normZipName(f.Name)
		if ignorable(nm) || !strings.HasPrefix(nm, prefix) {
			continue
		}
		rel := strings.TrimPrefix(nm, prefix)
		if rel == "" {
			continue
		}
		if !safeRelPath(rel) {
			return nil, fmt.Errorf("包内路径不合法（不能是绝对路径或含 .. 段）: %s", nm)
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("包内含符号链接，拒绝安装: %s", nm)
		}
		total += int64(f.UncompressedSize64)
		if total > maxExtractBytes {
			return nil, fmt.Errorf("解压后总大小超过 %d MB 上限", maxExtractBytes>>20)
		}
		if len(pkg.Files) >= maxPackageFiles {
			return nil, fmt.Errorf("包内文件超过 %d 个上限", maxPackageFiles)
		}
		pkg.Files = append(pkg.Files, PackageFile{Name: rel, Size: int64(f.UncompressedSize64), z: f})
	}
	if len(pkg.Files) == 0 {
		return nil, fmt.Errorf("包里没有可解压的文件")
	}
	return pkg, nil
}

// Extract 把包内文件写进 dst。所有落盘路径都要再核一次是否仍在 dst 之内，
// 清单里的相对路径与 zip 条目名是两处独立输入，各校一次才踏实。
func (p *Package) Extract(dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	for _, f := range p.Files {
		target := filepath.Join(dst, filepath.FromSlash(f.Name))
		if !within(dst, target) {
			return fmt.Errorf("包内路径越界: %s", f.Name)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if f.z.Mode()&0o111 != 0 {
			mode = 0o755 // 可执行文件在 POSIX 上要留执行位
		}
		if err := writeEntry(f.z, target, mode, f.Size); err != nil {
			return fmt.Errorf("解压 %s 失败: %w", f.Name, err)
		}
	}
	return nil
}

func writeEntry(zf *zip.File, target string, mode os.FileMode, size int64) error {
	rc, err := zf.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	// 多留 1 字节：解压出来的实际大小与目录里声明的不一致时能当场发现。
	n, err := io.Copy(out, io.LimitReader(rc, size+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(target)
		return err
	}
	if n > size {
		_ = os.Remove(target)
		return fmt.Errorf("实际大小超过包内声明")
	}
	return nil
}

func readEntry(zf *zip.File, limit int64) ([]byte, error) {
	rc, err := zf.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	buf, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(buf)) > limit {
		return nil, fmt.Errorf("超过 %d 字节上限", limit)
	}
	return buf, nil
}

// normZipName 统一分隔符：有些打包工具写的是反斜杠。
func normZipName(s string) string {
	return strings.ReplaceAll(strings.TrimPrefix(s, "./"), "\\", "/")
}

// ignorable 跳过打包工具塞进来的噪声目录与文件。
func ignorable(name string) bool {
	if name == "" {
		return true
	}
	base := path.Base(name)
	if base == ".DS_Store" || strings.HasPrefix(base, "._") {
		return true
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "__MACOSX" {
			return true
		}
	}
	return false
}

// within 判断 target 是否仍在 dir 之内（解析符号链接之前的纯路径判断）。
func within(dir, target string) bool {
	rel, err := filepath.Rel(dir, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
