package containerapp

import (
	"context"
	"errors"
	"os"
	"strings"

	"github.com/google/uuid"
	"stacknest/server/internal/deploytoken"
)

// ImageUpdate 只接受镜像版本、明确基线和幂等编号，不允许修改容器配置。
type ImageUpdate struct {
	Image              string `json:"image"`
	ExpectedGeneration int64  `json:"expectedGeneration"`
	RequestID          string `json:"requestId"`
}

// imageRepository 去除版本标记，保留原有仓库地址，避免凭据被发送到另一仓库。
func imageRepository(image string) string {
	if repository, _, ok := strings.Cut(image, "@"); ok {
		return repository
	}
	if colon := strings.LastIndex(image, ":"); colon > strings.LastIndex(image, "/") {
		return image[:colon]
	}
	return image
}

// DeployImage 沿用加密配置，只改变镜像；存储事务再校验凭据、归属与当前代次。
func (s *Service) DeployImage(ctx context.Context, grant deploytoken.Grant, input ImageUpdate) (App, error) {
	return s.deployImage(ctx, grant, input, nil)
}

// AllowsDeployment 已明确选择来源的凭据可按授权切换，旧凭据仍须匹配当前来源。
func (a App) AllowsDeployment(t deploytoken.Token, upload bool) bool {
	return t.AllowsImage(upload) && (t.ImageSource != "" || a.AcceptsArchive() == upload)
}

// DeployArchive 只接受有上传权限的凭据，不接受调用方指定的本地引用。
func (s *Service) DeployArchive(ctx context.Context, grant deploytoken.Grant, input ImageUpdate, filename string, file *os.File) (App, error) {
	if !grant.AllowsImage(true) || file == nil || input.Image != "" {
		return App{}, deploytoken.ErrInvalid
	}
	input.Image = archivePrefix + uuid.NewString() + "/" + filename
	if _, ok := ArchiveID(input.Image); !ok {
		return App{}, ErrInvalid
	}
	return s.deployImage(ctx, grant, input, file)
}

// deployImage 复用同一个凭据复核、代次校验和入队事务。
func (s *Service) deployImage(ctx context.Context, grant deploytoken.Grant, input ImageUpdate, file *os.File) (App, error) {
	s.imageMu.RLock()
	defer s.imageMu.RUnlock()
	if !grant.AllowsImage(file != nil) {
		return App{}, deploytoken.ErrInvalid
	}
	if !ValidID(input.RequestID) || input.ExpectedGeneration < 1 {
		return App{}, invalid("请提供规范 requestId 和明确的 expectedGeneration")
	}
	a, err := s.Get(ctx, grant.AppID, Actor{ID: grant.OwnerID})
	if err != nil {
		return a, err
	}
	input.Image = strings.TrimSpace(input.Image)
	if !a.AllowsDeployment(grant.Token, file != nil) {
		return a, invalid("镜像来源已变化，请使用当前来源对应的部署 Token")
	}
	if file == nil && strings.HasPrefix(input.Image, archivePrefix) {
		return a, invalid("本地镜像必须通过镜像包上传")
	}
	if file == nil && !a.AcceptsArchive() && imageRepository(a.Image) != imageRepository(input.Image) {
		return a, invalid("自动部署只允许更新同一镜像仓库的版本；更换仓库请在后台修改")
	}
	if file == nil && !strings.Contains(input.Image, "@") && strings.LastIndex(input.Image, ":") <= strings.LastIndex(input.Image, "/") {
		return a, invalid("请明确指定镜像标签或 SHA-256 摘要")
	}
	spec, err := open(s.secret, a.ID, a.Sealed)
	if err != nil {
		return a, err
	}
	// 仅同一仓库的版本更新可沿用私有拉取凭据。
	if file != nil || a.AcceptsArchive() {
		spec.Registry = nil
	}
	spec.Image = input.Image
	if err = spec.Validate(); err != nil {
		return a, err
	}
	if err = s.runtime.Health(ctx); err != nil {
		return a, ErrUnavailable
	}
	if err = s.guard.Check(2 * MaxImageBytes); err != nil {
		return a, invalid("磁盘可用空间不足，已暂停部署")
	}
	a.Sealed, err = seal(s.secret, a.ID, spec)
	if err != nil {
		return a, err
	}
	if file != nil {
		if a.Generation != input.ExpectedGeneration {
			return a, ErrConflict
		}
		id, _ := ArchiveID(input.Image)
		if err := s.stageArchive(id, file); err != nil {
			return a, ErrUnavailable
		}
	}
	generation, err := s.store.SaveAppImage(ctx, a, grant, input)
	if err != nil {
		if file != nil && (errors.Is(err, ErrConflict) || errors.Is(err, ErrBusy) || errors.Is(err, ErrQuota) || errors.Is(err, ErrNotFound) || errors.Is(err, deploytoken.ErrInvalid)) {
			s.releaseArchive(input.Image)
		}
		return a, err
	}
	a, err = s.Get(ctx, grant.AppID, Actor{ID: grant.OwnerID})
	if err == nil && a.Generation != generation {
		err = ErrConflict
	}
	return a, err
}
