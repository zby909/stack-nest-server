package containerapp

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

const archivePrefix = "upload://"

// AcceptsArchive 判断当前是否为空应用或镜像包来源，供默认选择和旧 Token 使用。
func (a App) AcceptsArchive() bool {
	_, ok := ArchiveID(a.Image)
	return ok || a.Status == "empty" || a.Status == "error" && a.Image == ""
}

// ArchiveID 从平台内部引用提取规范编号，文件名只用于展示，绝不参与路径计算。
func ArchiveID(image string) (string, bool) {
	id, name, ok := strings.Cut(strings.TrimPrefix(image, archivePrefix), "/")
	if !strings.HasPrefix(image, archivePrefix) || !ok || !ValidID(id) || len(name) > 200 || !strings.HasSuffix(strings.ToLower(name), ".tar") || strings.ContainsAny(name, "/\\") || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", false
	}
	return id, true
}

// ArchiveTag 使用服务端生成的新编号隔离用户标签。
func ArchiveTag(id string) string { return "stacknest-upload-" + id + ":local" }

// SaveArchive 将已通过上传摘要校验的文件交给队列，外部不能指定导入路径或标签。
func (s *Service) SaveArchive(ctx context.Context, id string, actor Actor, input Input, generation int64, filename string, file *os.File) (App, error) {
	if file == nil || input.Image != "" || input.Registry != nil {
		return App{}, invalid("请选择一种镜像来源，上传镜像包无需仓库凭据")
	}
	input.Image = archivePrefix + uuid.NewString() + "/" + filename
	if _, ok := ArchiveID(input.Image); !ok {
		return App{}, invalid("请使用 docker save 导出的 .tar 文件")
	}
	return s.save(ctx, id, actor, input, generation, file)
}

// stageArchive 给队列建立独立硬链接，不复制大文件，也不依赖上传会话的有效期。
func (s *Service) stageArchive(id string, file *os.File) error {
	dir := filepath.Join(s.guard.Dir, "app-imports")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > MaxImageBytes {
		return ErrInvalid
	}
	return os.Link(file.Name(), filepath.Join(dir, id+".tar"))
}

// releaseArchive 仅清除已结束任务的暂存包，不操作 Docker 镜像和持久化目录。
func (s *Service) releaseArchive(image string) {
	id, ok := ArchiveID(image)
	if !ok || s.guard == nil {
		return
	}
	if err := os.Remove(filepath.Join(s.guard.Dir, "app-imports", id+".tar")); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("remove staged image", "id", id)
	}
}

// CleanStagedImages 回收进程中断留下的孤儿包，查询失败时保守跳过。
func (s *Service) CleanStagedImages(ctx context.Context) {
	if s.guard == nil {
		return
	}
	dir := filepath.Join(s.guard.Dir, "app-imports")
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return
	}
	apps, err := s.List(ctx, Actor{Admin: true})
	if err != nil {
		return
	}
	protected := map[string]bool{}
	for _, a := range apps {
		if id, ok := ArchiveID(a.Image); ok && (a.Status == "pending" || a.Status == "deploying") {
			protected[id] = true
		}
	}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".tar")
		if !ok || !ValidID(id) || protected[id] {
			continue
		}
		if info, e := entry.Info(); e == nil && info.Mode().IsRegular() && time.Since(info.ModTime()) > 24*time.Hour {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}
