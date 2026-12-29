package containerapp

import (
	"context"
	"time"
)

// Deployment 保存最近部署的摘要，凭据与环境变量不进入历史记录。
type Deployment struct {
	Generation int64      `json:"generation"`
	Image      string     `json:"image"`
	ImageID    string     `json:"imageId,omitempty"`
	ActorEmail string     `json:"actorEmail"`
	Source     string     `json:"source"`
	Status     string     `json:"status"`
	Message    string     `json:"message,omitempty"`
	QueuedAt   time.Time  `json:"queuedAt"`
	StartedAt  *time.Time `json:"startedAt,omitempty"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
}

// RollbackTarget 标识上一份成功使用的不同镜像，不向调用方提供历史运行配置。
type RollbackTarget struct {
	Generation int64  `json:"generation"`
	Image      string `json:"image"`
	ImageID    string `json:"imageId"`
}

// previousImage 只允许从本应用已生效的版本回退，失败的首次部署没有目标。
func (s *Service) previousImage(ctx context.Context, a App) (*RollbackTarget, error) {
	if a.ActiveSealed == "" || !ValidImageID(a.ImageID) || a.Status == "pending" || a.Status == "deploying" || a.Status == "empty" {
		return nil, nil
	}
	return s.store.PreviousAppImage(ctx, a.ID, a.ImageID)
}

// History 按归属读取部署历史，回退目标独立于十条可见记录。
func (s *Service) History(ctx context.Context, id string, actor Actor) ([]Deployment, *RollbackTarget, error) {
	a, err := s.Get(ctx, id, actor)
	if err != nil {
		return nil, nil, err
	}
	items, err := s.store.AppDeployments(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	target, err := s.previousImage(ctx, a)
	return items, target, err
}

// Rollback 沿用当前配置，只接受由历史代次选出的本地镜像，不接受调用方提供的镜像地址。
func (s *Service) Rollback(ctx context.Context, id string, actor Actor, expected, targetGeneration int64) (App, error) {
	if expected < 1 || targetGeneration < 1 {
		return App{}, invalid("请提供当前代次和回退目标代次")
	}
	s.imageMu.RLock()
	defer s.imageMu.RUnlock()
	a, err := s.Get(ctx, id, actor)
	if err != nil {
		return App{}, err
	}
	if a.Generation != expected || a.Status == "pending" || a.Status == "deploying" {
		return App{}, ErrConflict
	}
	target, err := s.previousImage(ctx, a)
	if err != nil {
		return App{}, err
	}
	if target == nil || target.Generation != targetGeneration || !ValidImageID(target.ImageID) || target.ImageID == a.ImageID {
		return App{}, ErrConflict
	}
	spec, err := open(s.secret, a.ID, a.ActiveSealed)
	if err != nil {
		return App{}, err
	}
	if _, local := ArchiveID(target.Image); local || imageRepository(target.Image) != imageRepository(spec.Image) {
		spec.Registry = nil
	}
	spec.Image = target.Image
	if err = spec.Validate(); err != nil {
		return App{}, err
	}
	if s.runtime.Health(ctx) != nil {
		return App{}, ErrUnavailable
	}
	if err = s.guard.Check(0); err != nil {
		return App{}, invalid("磁盘可用空间不足，已暂停部署")
	}
	a.Sealed, err = seal(s.secret, id, spec)
	if err != nil {
		return App{}, err
	}
	a.Image, a.RollbackImageID, a.Status = target.Image, target.ImageID, "pending"
	a.MemoryMiB, a.CPUs = spec.MemoryMiB, spec.CPUs
	if err = s.store.SaveApp(ctx, a, actor, false); err != nil {
		return App{}, err
	}
	return s.Get(ctx, id, actor)
}
