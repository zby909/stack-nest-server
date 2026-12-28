package containerapp

import (
	"context"
	"errors"
	"time"
)

// InspectRequest 仅接受仓库引用，禁止通过探测接口访问其他应用的本地归档。
type InspectRequest struct {
	Image    string    `json:"image"`
	Registry *Registry `json:"registry,omitempty"`
}

// ImageMetadata 不透传镜像环境、启动参数、凭据或标签。
type ImageMetadata struct {
	OS           string   `json:"os"`
	Architecture string   `json:"architecture"`
	Ports        []int    `json:"ports"`
	Volumes      []string `json:"volumes"`
	SizeBytes    int64    `json:"sizeBytes"`
}

// Spec 复用部署入口的镜像引用与凭据约束。
func (i InspectRequest) Spec() (Spec, error) {
	s := Spec{Image: i.Image, Registry: i.Registry, Port: 80, CPUs: 0.1, MemoryMiB: 64}
	if _, ok := ArchiveID(i.Image); ok {
		return Spec{}, invalid("请填写仓库镜像地址")
	}
	return s, s.Validate()
}

// InspectImage 仅手动预拉，和镜像清理互斥，不创建应用或启动容器。
func (s *Service) InspectImage(ctx context.Context, input InspectRequest) (ImageMetadata, error) {
	if _, err := input.Spec(); err != nil {
		return ImageMetadata{}, err
	}
	runtime, ok := s.runtime.(interface {
		InspectImage(context.Context, InspectRequest) (ImageMetadata, error)
	})
	if !ok {
		return ImageMetadata{}, ErrUnavailable
	}
	if !s.imageMu.TryRLock() {
		return ImageMetadata{}, ErrBusy
	}
	defer s.imageMu.RUnlock()
	task, cancel := context.WithTimeout(ctx, 95*time.Second)
	defer cancel()
	return runtime.InspectImage(task, input)
}

// InspectImage 通过内部 socket 请求受限的元数据。
func (c *Client) InspectImage(ctx context.Context, input InspectRequest) (ImageMetadata, error) {
	var value ImageMetadata
	err := c.call(ctx, "POST", "/images/inspect", input, &value)
	if err != nil && err.Error() == ErrBusy.Error() {
		return value, ErrBusy
	}
	if err != nil && !errors.Is(err, ErrUnavailable) {
		return value, invalid("无法检查镜像，请检查仓库地址、权限、大小和网络")
	}
	return value, err
}
