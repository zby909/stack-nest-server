package containerapp

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"
	"stacknest/server/internal/activity"
)

var imageIDPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
var ErrImageProtected = errors.New("镜像仍被引用或不在可清理范围，请刷新清单")

// ValidImageID 只接受完整内容编号，禁止用可变标签删除镜像。
func ValidImageID(id string) bool { return imageIDPattern.MatchString(id) }

// ImageUsage 展示逻辑体积与清理资格，共享镜像层不重复承诺可释放空间。
type ImageUsage struct {
	ID        string   `json:"id"`
	Tags      []string `json:"tags"`
	SizeBytes int64    `json:"sizeBytes"`
	Managed   bool     `json:"managed"`
	Removable bool     `json:"removable"`
	Reason    string   `json:"reason"`
}

// ImageInventory 包含宿主镜像层的合计大小及逐项清理检查结果。
type ImageInventory struct {
	TotalBytes int64        `json:"totalBytes"`
	Images     []ImageUsage `json:"images"`
}

// ImageRequest 由 API 根据数据库生成引用保护，浏览器只能选择确切镜像编号。
type ImageRequest struct {
	ID                string   `json:"id,omitempty"`
	Protected         []string `json:"protected"`
	ExpectedReference string   `json:"expectedReference,omitempty"`
}

// ImageRuntime 将镜像管理限制为清单和单个非强制删除。
type ImageRuntime interface {
	Images(context.Context, ImageRequest) (ImageInventory, error)
	DeleteImage(context.Context, ImageRequest) error
}

type imagePlan struct {
	refs  []string
	older map[string]string
}

// imageReferences 全局保护当前、待部署、恢复配置和最近两版，仅为刚成功的部署选出旧镜像。
func (s *Service) imageReferences(ctx context.Context, deleting bool, completed map[string]int64) (imagePlan, error) {
	apps, err := s.store.Apps(ctx, Actor{Admin: true})
	if err != nil {
		return imagePlan{}, err
	}
	history, err := s.store.AppImageHistory(ctx)
	if err != nil {
		return imagePlan{}, err
	}
	plan := imagePlan{older: make(map[string]string)}
	for _, app := range apps {
		if deleting && (app.Status == "pending" || app.Status == "deploying") {
			return imagePlan{}, ErrBusy
		}
		if app.ImageID != "" {
			plan.refs = append(plan.refs, app.ImageID)
		}
		items := history[app.ID]
		for i, item := range items {
			if i < 2 {
				plan.refs = append(plan.refs, item.ImageID)
			} else if generation, ok := completed[app.ID]; ok && app.Status == "ready" && app.Generation == generation &&
				items[0].Generation == generation && items[0].ImageID == app.ImageID && ValidImageID(item.ImageID) && item.Image != "" {
				plan.older[item.ImageID] = item.Image
			}
		}
		for _, sealed := range []string{app.Sealed, app.ActiveSealed} {
			if sealed == "" {
				continue
			}
			spec, err := open(s.secret, app.ID, sealed)
			if err != nil {
				return imagePlan{}, err
			}
			if id, ok := ArchiveID(spec.Image); ok {
				plan.refs = append(plan.refs, ArchiveTag(id))
			} else if spec.Image != "" {
				plan.refs = append(plan.refs, spec.Image)
			}
		}
	}
	slices.Sort(plan.refs)
	plan.refs = slices.Compact(plan.refs)
	for _, ref := range plan.refs {
		delete(plan.older, ref)
	}
	return plan, nil
}

// Images 读取超管清单，引用读取或运行器失败时不提供可删除结果。
func (s *Service) Images(ctx context.Context) (ImageInventory, error) {
	runtime, ok := s.runtime.(ImageRuntime)
	if !ok {
		return ImageInventory{}, ErrUnavailable
	}
	plan, err := s.imageReferences(ctx, false, nil)
	if err != nil {
		return ImageInventory{}, err
	}
	return runtime.Images(ctx, ImageRequest{Protected: plan.refs})
}

// DeleteImage 与新任务入队互斥，删除前重新读取所有应用的保护引用。
func (s *Service) DeleteImage(ctx context.Context, id string) error {
	if !ValidImageID(id) {
		return invalid("镜像编号无效")
	}
	if !s.imageMu.TryLock() {
		return ErrBusy
	}
	defer s.imageMu.Unlock()
	runtime, ok := s.runtime.(ImageRuntime)
	if !ok {
		return ErrUnavailable
	}
	plan, err := s.imageReferences(ctx, true, nil)
	if err != nil {
		return err
	}
	return runtime.DeleteImage(ctx, ImageRequest{ID: id, Protected: plan.refs})
}

// retireImages 在队列空闲时限时清理。清单只用于筛选，运行器删除前仍会重新核验。
func (s *Service) retireImages(ctx context.Context, completed map[string]int64) {
	runtime, ok := s.runtime.(ImageRuntime)
	if !ok || !s.imageMu.TryLock() {
		return
	}
	defer s.imageMu.Unlock()
	task, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	plan, err := s.imageReferences(task, true, completed)
	if err != nil || len(plan.older) == 0 {
		return
	}
	inventory, err := runtime.Images(task, ImageRequest{Protected: plan.refs})
	if err != nil {
		slog.Warn("skip image retention", "error", err)
		return
	}
	for _, item := range inventory.Images {
		ref, found := plan.older[item.ID]
		if !found || !item.Managed || !item.Removable || task.Err() != nil {
			continue
		}
		request := ImageRequest{ID: item.ID, Protected: plan.refs, ExpectedReference: ref}
		if err := runtime.DeleteImage(task, request); err != nil {
			slog.Warn("skip old app image", "id", item.ID, "error", err)
			continue
		}
		if s.activity != nil {
			event := activity.Event{ID: uuid.NewString(), CreatedAt: time.Now().UTC(), Action: "app-image-delete", Actor: "StackNest", Status: "succeeded", Message: "自动清理历史镜像 " + item.ID}
			if err := s.activity.Append(event); err != nil {
				slog.Error("record image retention", "error", err)
			}
		}
	}
}

// Images 按需读取镜像空间，避免持续轮询 Docker 磁盘统计。
func (c *Client) Images(ctx context.Context, input ImageRequest) (ImageInventory, error) {
	task, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	var value ImageInventory
	err := c.call(task, "POST", "/images/list", input, &value)
	return value, imageError(err)
}

// DeleteImage 使用非强制单镜像操作，运行器重新验证归属与全部容器引用。
func (c *Client) DeleteImage(ctx context.Context, input ImageRequest) error {
	task, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	return imageError(c.call(task, "POST", "/images/delete", input, nil))
}

// imageError 仅将已知冲突跨越运行器边界，其他失败统一返回不可用。
func imageError(err error) error {
	if err == nil {
		return nil
	}
	for _, known := range []error{ErrBusy, ErrImageProtected, ErrNotFound} {
		if err.Error() == known.Error() {
			return known
		}
	}
	return ErrUnavailable
}
