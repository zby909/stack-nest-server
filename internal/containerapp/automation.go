package containerapp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"

	"github.com/google/uuid"
	"stacknest/server/internal/deploytoken"
)

// ImageUpdate 可携带受限配置补丁，回执摘要只由服务端生成。
type ImageUpdate struct {
	Image              string          `json:"image"`
	ExpectedGeneration int64           `json:"expectedGeneration"`
	RequestID          string          `json:"requestId"`
	ConfigPatch        json.RawMessage `json:"configPatch,omitempty"`
	ConfigMAC          string          `json:"-"`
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

// DeployImage 仅更新同一仓库的镜像，配置补丁由部署事务复核权限。
func (s *Service) DeployImage(ctx context.Context, grant deploytoken.Grant, input ImageUpdate) (App, error) {
	if strings.TrimSpace(input.Image) == "" {
		return App{}, ErrInvalid
	}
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

// ArchiveReceipt 仅用于已核对归属、内容和代次的上传回执。空镜像只能查回执，不能入队。
func (s *Service) ArchiveReceipt(ctx context.Context, grant deploytoken.Grant, input ImageUpdate) (App, error) {
	if input.Image != "" || !grant.AllowsImage(true) {
		return App{}, deploytoken.ErrInvalid
	}
	return s.deployImage(ctx, grant, input, nil)
}

// deployImage 复用同一个凭据复核、代次校验和入队事务。
func (s *Service) deployImage(ctx context.Context, grant deploytoken.Grant, input ImageUpdate, file *os.File) (App, error) {
	s.imageMu.RLock()
	defer s.imageMu.RUnlock()
	upload := file != nil || input.Image == ""
	if !grant.AllowsImage(upload) {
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
	if !a.AllowsDeployment(grant.Token, upload) {
		return a, invalid("镜像来源已变化，请使用当前来源对应的部署 Token")
	}
	if file == nil && strings.HasPrefix(input.Image, archivePrefix) {
		return a, invalid("本地镜像必须通过镜像包上传")
	}
	patch, err := s.bindConfiguration(&input, a.ID, grant.CanConfigure)
	if err != nil {
		return a, err
	}
	// 只核对上次回执，不再次合并、暂存文件、检查运行器或提交任务。
	if a.Generation != input.ExpectedGeneration || input.Image == "" {
		if a.Generation != input.ExpectedGeneration+1 {
			return a, ErrConflict
		}
		if upload {
			input.Image = ""
		}
		_, err = s.store.SaveAppImage(ctx, a, grant, input)
		return a, err
	}
	if a.Status == "pending" || a.Status == "deploying" {
		return a, ErrBusy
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
	if input.ConfigPatch != nil {
		spec, err = patch.Merge(spec)
		if err != nil {
			return a, err
		}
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
		id, _ := ArchiveID(input.Image)
		if err := s.stageArchive(id, file); err != nil {
			return a, ErrUnavailable
		}
	}
	generation, err := s.store.SaveAppImage(ctx, a, grant, input)
	if err != nil {
		if file != nil && (errors.Is(err, ErrConflict) || errors.Is(err, ErrBusy) || errors.Is(err, ErrQuota) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrConfigureDenied) || errors.Is(err, deploytoken.ErrInvalid)) {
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
