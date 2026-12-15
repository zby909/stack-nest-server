package dockerrunner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"

	"stacknest/server/internal/containerapp"
	"stacknest/server/internal/storage"
)

var (
	errImageArchive = errors.New("镜像包格式无效，请用 docker save 导出单个 .tar 镜像（不支持 docker export）")
	errImageLayer   = errors.New("镜像层损坏、摘要不符或格式不支持，请重新导出镜像")
	errImageLimit   = errors.New("镜像包或解压后的镜像超过 2 GiB")
)

type archiveManifest struct {
	Config   string
	RepoTags []string
	Layers   []string
}

type archivePart struct {
	offset, size int64
}

type imageLayer struct {
	archivePart
	plain int64
}

type savedImage struct {
	source io.ReaderAt
	config []byte
	id     string
	layers []imageLayer
}

// archiveIndex 仅建立外层普通文件的偏移表，不解包路径、链接或稀疏文件。
func archiveIndex(ctx context.Context, src io.ReaderAt, size int64) (map[string]archivePart, error) {
	if size <= 0 || size > containerapp.MaxImageBytes {
		return nil, errImageLimit
	}
	entries := map[string]archivePart{}
	input := io.NewSectionReader(src, 0, size)
	tr := tar.NewReader(input)
	for i := 0; i < 1024; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h, err := tr.Next()
		if err == io.EOF {
			return entries, nil
		}
		if err != nil {
			return nil, errImageArchive
		}
		name := strings.TrimPrefix(strings.TrimSuffix(h.Name, "/"), "./")
		if len(name) > 512 || !fs.ValidPath(name) || strings.Contains(name, "\\") {
			return nil, errImageArchive
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		if h.Typeflag != tar.TypeReg || name == "." || h.Size < 0 {
			return nil, errImageArchive
		}
		for key := range h.PAXRecords {
			if strings.HasPrefix(key, "GNU.sparse.") {
				return nil, errImageArchive
			}
		}
		if _, ok := entries[name]; ok {
			return nil, errImageArchive
		}
		pos, err := input.Seek(0, io.SeekCurrent)
		if err != nil || h.Size > size-pos {
			return nil, errImageArchive
		}
		entries[name] = archivePart{pos, h.Size}
	}
	return nil, errImageArchive
}

// metadata 严格限制清单和配置的内存用量。
func (p archivePart) metadata(src io.ReaderAt) ([]byte, error) {
	if p.size <= 0 || p.size > 1<<20 {
		return nil, errImageArchive
	}
	b := make([]byte, p.size)
	if _, err := src.ReadAt(b, p.offset); err != nil {
		return nil, errImageArchive
	}
	return b, nil
}

// openLayer 兼容经典 Docker 和使用 gzip 层的新版 docker save。
func (p archivePart) openLayer(src io.ReaderAt) (io.ReadCloser, error) {
	section := io.NewSectionReader(src, p.offset, p.size)
	var magic [2]byte
	if _, err := section.ReadAt(magic[:], 0); err != nil {
		return nil, errImageLayer
	}
	if magic == [2]byte{0x1f, 0x8b} {
		gz, err := gzip.NewReader(section)
		if err != nil {
			return nil, errImageLayer
		}
		return gz, nil
	}
	return io.NopCloser(section), nil
}

type layerReader struct {
	ctx context.Context
	io.Reader
}

// Read 在遍历大层和跳过文件体的过程中响应取消。
func (r layerReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(b)
}

// verifyLayer 同时限制解压字节、稀疏文件逻辑体积和条目数，按完整未压缩 tar 核对 DiffID。
func (p archivePart) verifyLayer(ctx context.Context, src io.ReaderAt, want string, budget int64, files *int, logical *int64) (int64, error) {
	body, err := p.openLayer(src)
	if err != nil {
		return 0, err
	}
	defer body.Close()
	hash := sha256.New()
	limited := &io.LimitedReader{R: layerReader{ctx, body}, N: budget + 1}
	stream := io.TeeReader(limited, hash)
	tr := tar.NewReader(stream)
	for {
		h, err := tr.Next()
		if limited.N == 0 {
			return 0, errImageLimit
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, errImageLayer
		}
		*files++
		if *files > 500000 {
			return 0, errors.New("镜像文件数量超过 50 万")
		}
		if h.Size > containerapp.MaxImageBytes-*logical {
			return 0, errImageLimit
		}
		*logical += h.Size
	}
	if _, err = io.Copy(io.Discard, stream); err != nil {
		return 0, errImageLayer
	}
	if limited.N == 0 {
		return 0, errImageLimit
	}
	size := budget + 1 - limited.N
	if size < 512 || fmt.Sprintf("sha256:%x", hash.Sum(nil)) != want {
		return 0, errImageLayer
	}
	return size, nil
}

// readSavedImage 只读取 Docker 清单指定的一个镜像，在接触 Docker 前校验全部层和镜像约束。
func (r *Runner) readSavedImage(ctx context.Context, src io.ReaderAt, size int64, spec containerapp.Spec) (savedImage, error) {
	image := savedImage{source: src}
	parts, err := archiveIndex(ctx, src, size)
	if err != nil {
		return image, err
	}
	manifest, err := parts["manifest.json"].metadata(src)
	var entries []archiveManifest
	if err != nil || json.Unmarshal(manifest, &entries) != nil || len(entries) != 1 || len(entries[0].Layers) > 125 {
		return image, errImageArchive
	}
	entry := entries[0]
	image.config, err = parts[entry.Config].metadata(src)
	var config struct {
		Os, Architecture string
		Config           struct{ Volumes map[string]any }
		RootFS           struct {
			Type    string
			DiffIDs []string `json:"diff_ids"`
		}
	}
	if err != nil || json.Unmarshal(image.config, &config) != nil || config.RootFS.Type != "layers" || len(config.RootFS.DiffIDs) != len(entry.Layers) {
		return image, errImageArchive
	}
	if err = r.validateImage(imageInfo{Os: config.Os, Architecture: config.Architecture, Config: config.Config}, spec); err != nil {
		return image, err
	}
	image.id = fmt.Sprintf("sha256:%x", sha256.Sum256(image.config))
	var files int
	var used, logical int64
	for i, name := range entry.Layers {
		part := parts[name]
		n, err := part.verifyLayer(ctx, src, config.RootFS.DiffIDs[i], containerapp.MaxImageBytes-used, &files, &logical)
		if err != nil {
			return image, err
		}
		used += n
		image.layers = append(image.layers, imageLayer{part, n})
	}
	return image, nil
}

// write 重建最小 Docker archive。原始标签、仓库映射、额外索引和外层路径均不会传给 Docker。
func (s savedImage) write(ctx context.Context, out io.Writer, tag string, guard *storage.Guard) error {
	tw := tar.NewWriter(out)
	// part 仅写固定命名、固定长度的普通文件。
	part := func(name string, n int64, src io.Reader) error {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: n}); err != nil {
			return err
		}
		written, err := storage.Copy(ctx, guard, tw, io.LimitReader(src, n), 128<<20)
		if err != nil {
			return err
		}
		if written != n {
			return io.ErrUnexpectedEOF
		}
		return nil
	}
	manifest := archiveManifest{Config: strings.TrimPrefix(s.id, "sha256:") + ".json", RepoTags: []string{tag}, Layers: []string{}}
	if err := part(manifest.Config, int64(len(s.config)), bytes.NewReader(s.config)); err != nil {
		return err
	}
	for i, layer := range s.layers {
		name := fmt.Sprintf("layer-%d/layer.tar", i)
		stream, err := layer.openLayer(s.source)
		if err != nil {
			return err
		}
		err = part(name, layer.plain, stream)
		stream.Close()
		if err != nil {
			return err
		}
		manifest.Layers = append(manifest.Layers, name)
	}
	payload, err := json.Marshal([]archiveManifest{manifest})
	if err != nil {
		return err
	}
	if err = part("manifest.json", int64(len(payload)), bytes.NewReader(payload)); err != nil {
		return err
	}
	return tw.Close()
}
