package deployclient

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	checkJSONLimit = 1 << 20
	checkBlockSize = 512
)

var (
	errCheckFile    = errors.New("请选择可读的 docker save .tar 普通文件，非空且不超过 2 GiB，文件名最长 200 字节")
	errCheckArchive = errors.New("镜像包格式无效或元数据超限")
	errCheckLayer   = errors.New("镜像层无效")
	errCheckSize    = errors.New("镜像层超过大小限制")
)

type checkPart struct {
	offset int64
	size   int64
}

// openAppArchive 拒绝设备和管道，预检、摘要和分片共用唯一一次打开的普通文件。
func openAppArchive(filename string) (*os.File, os.FileInfo, error) {
	name := filepath.Base(filename)
	before, err := os.Stat(filename)
	if err != nil || !validAppArchiveFile(name, before) || !utf8.ValidString(name) || strings.ContainsAny(name, "/\\") || strings.ContainsFunc(name, unicode.IsControl) {
		return nil, nil, errCheckFile
	}
	f, err := os.Open(filename)
	if err != nil {
		return nil, nil, errCheckFile
	}
	info, err := f.Stat()
	if err != nil || !os.SameFile(before, info) || !validAppArchiveFile(name, info) {
		f.Close()
		return nil, nil, errCheckFile
	}
	return f, info, nil
}

// archiveUnchanged 只复核已打开的文件，避免路径被替换后检查和上传使用不同内容。
func archiveUnchanged(f *os.File, info os.FileInfo) bool {
	after, err := f.Stat()
	return err == nil && after.Size() == info.Size() && after.ModTime().Equal(info.ModTime())
}

// inspectCheckArchive 只采用根清单指定的配置和层，与 Runner 一样不按标签或附加索引猜测目标。
func inspectCheckArchive(ctx context.Context, src io.ReaderAt, size int64) (checkedImage, error) {
	parts, err := indexCheckArchive(ctx, src, size)
	if err != nil {
		return checkedImage{}, err
	}
	manifest, err := readCheckManifest(src, parts)
	if err != nil {
		return checkedImage{}, err
	}
	image, err := readCheckConfig(src, parts[manifest.Config], manifest.Layers)
	if err != nil {
		return checkedImage{}, err
	}
	budget := layerBudget{bytes: maxAppImageBytes, logical: maxAppImageBytes, files: 500000}
	for _, name := range manifest.Layers {
		if err := budget.measure(ctx, src, parts[name]); err != nil {
			return checkedImage{}, err
		}
	}
	image.SizeBytes = maxAppImageBytes - budget.bytes
	return image, ctx.Err()
}

// indexCheckArchive 按偏移跳过文件体，不展开路径。限制条目总数和扩展头，避免稀疏文件或超长元数据耗尽内存。
func indexCheckArchive(ctx context.Context, src io.ReaderAt, size int64) (map[string]checkPart, error) {
	if size < 2*checkBlockSize || size > maxAppImageBytes || size%checkBlockSize != 0 {
		return nil, errCheckArchive
	}
	parts := make(map[string]checkPart)
	// 部分导出器重复写入目录头，只有同名文件或文件与目录冲突才有歧义。
	dirs := make(map[string]bool)
	var offset, headers int64
	for i := 0; i < 1024; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// 单独限读每个 tar 头，普通文件只在清单引用后按需读取。
		const headerLimit = 2 << 20
		header := &io.LimitedReader{R: io.NewSectionReader(src, offset, size-offset), N: headerLimit}
		h, err := tar.NewReader(header).Next()
		consumed := headerLimit - header.N
		offset += consumed
		headers += consumed
		if err == io.EOF {
			// archive/tar 也接受缺失结束块的流，这里要求完整双零块和有界的纯零填充。
			if consumed != 2*checkBlockSize || size-offset > 1<<20 {
				return nil, errCheckArchive
			}
			tail := make([]byte, size-offset+2*checkBlockSize)
			if _, err := src.ReadAt(tail, offset-2*checkBlockSize); err != nil || bytes.Count(tail, []byte{0}) != len(tail) {
				return nil, errCheckArchive
			}
			return parts, nil
		}
		if err != nil || headers > 8<<20 || h.Linkname != "" || h.Size < 0 || h.Size > size-offset {
			return nil, errCheckArchive
		}
		for key := range h.PAXRecords {
			if strings.HasPrefix(key, "GNU.sparse.") {
				return nil, errCheckArchive
			}
		}
		name := strings.TrimPrefix(strings.TrimSuffix(h.Name, "/"), "./")
		if len(name) > 512 || !fs.ValidPath(name) || strings.ContainsAny(name, "\\:") || strings.ContainsFunc(name, unicode.IsControl) {
			return nil, errCheckArchive
		}
		if _, duplicate := parts[name]; duplicate {
			return nil, errCheckArchive
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if h.Size != 0 {
				return nil, errCheckArchive
			}
			dirs[name] = true
		case tar.TypeReg:
			if name == "." || dirs[name] || strings.HasSuffix(h.Name, "/") {
				return nil, errCheckArchive
			}
			parts[name] = checkPart{offset: offset, size: h.Size}
		default:
			return nil, errCheckArchive
		}
		offset += (h.Size + checkBlockSize - 1) / checkBlockSize * checkBlockSize
	}
	return nil, errCheckArchive
}
