package containerapp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"stacknest/server/internal/activity"
	"stacknest/server/internal/storage"
)

// Service 在所有权校验后加密配置，并执行可恢复的串行任务队列。
type Service struct {
	imageMu  sync.RWMutex
	store    Store
	runtime  Runtime
	secret   string
	guard    *storage.Guard
	activity *activity.Store
}

// New 创建单实例应用服务，运行器未配置时保持静态功能可用。
func New(store Store, runtime Runtime, secret string, guard *storage.Guard, events *activity.Store) *Service {
	return &Service{store: store, runtime: runtime, secret: secret, guard: guard, activity: events}
}

// Runtime 返回受限的站点代理运行器。
func (s *Service) Runtime() Runtime { return s.runtime }

// view 从密文填充可公开字段，永不返回环境变量值和仓库密码。
func (s *Service) view(a App) (App, error) {
	a.Canceled = a.Error == ErrDeployCanceled.Error()
	spec, err := open(s.secret, a.ID, a.Sealed)
	if err != nil {
		return a, err
	}
	a.Image, a.Port, a.MemoryMiB, a.CPUs, a.DataPath = spec.Image, spec.Port, spec.MemoryMiB, spec.CPUs, spec.DataPath
	a.ExtraDataPaths = spec.ExtraDataPaths
	a.HasCmd, a.HasEntrypoint = len(spec.Cmd) > 0, len(spec.Entrypoint) > 0
	a.HealthPath = spec.HealthPath
	a.StartupTimeoutSeconds = int(spec.StartupTimeout() / time.Second)
	a.EnvKeys = []string{}
	for key := range spec.Env {
		a.EnvKeys = append(a.EnvKeys, key)
	}
	sort.Strings(a.EnvKeys)
	a.HasRegistry = spec.Registry != nil
	return a, nil
}

// List 仅返回调用者能管理的应用。
func (s *Service) List(ctx context.Context, actor Actor) ([]App, error) {
	values, err := s.store.Apps(ctx, actor)
	if err != nil {
		return nil, err
	}
	for i := range values {
		values[i], err = s.view(values[i])
		if err != nil {
			return nil, err
		}
	}
	return values, nil
}

// Get 同时验证规范编号和归属。
func (s *Service) Get(ctx context.Context, id string, actor Actor) (App, error) {
	if !ValidID(id) {
		return App{}, ErrNotFound
	}
	a, err := s.store.App(ctx, id, actor)
	if err != nil {
		return a, err
	}
	return s.view(a)
}

// Save 先检查资源与磁盘，再保存任务；编辑时保留未替换的敏感信息。
func (s *Service) Save(ctx context.Context, id string, actor Actor, input Input, generation int64) (App, error) {
	return s.save(ctx, id, actor, input, generation, nil)
}

// save 上传来源只由已校验的文件建立。直接提交本地引用时，只能沿用本应用已运行的版本。
func (s *Service) save(ctx context.Context, id string, actor Actor, input Input, generation int64, archive *os.File) (App, error) {
	s.imageMu.RLock()
	defer s.imageMu.RUnlock()
	create := id == ""
	input.Image = strings.TrimSpace(input.Image)
	uploadID, local := ArchiveID(input.Image)
	if local && (input.Registry != nil || (create && archive == nil)) {
		return App{}, invalid("请上传本应用的镜像包")
	}
	var a App
	if create {
		if input.EnvPatch != nil {
			return a, invalid("新应用请使用完整环境变量配置")
		}
		a.ID = uuid.NewString()
		a.Slug = strings.TrimSpace(input.Slug)
		a.OwnerID = actor.ID
	} else {
		var err error
		a, err = s.Get(ctx, id, actor)
		if err != nil {
			return a, err
		}
		if a.Generation != generation {
			return a, ErrBusy
		}
		if input.Empty && a.Status != "empty" {
			return a, invalid("已有镜像的应用不能改为空应用")
		}
		previous, err := open(s.secret, id, a.Sealed)
		if err != nil {
			return a, err
		}
		if local && archive == nil && (previous.Image != input.Image || a.ActiveSealed == "" || !ValidImageID(a.ImageID)) {
			return a, invalid("不能使用其他应用的本地镜像，请重新上传镜像包")
		}
		// 旧管理端未发送新增字段时保留原值，显式空数组用于清除。
		if input.Cmd == nil {
			input.Cmd = previous.Cmd
		}
		if input.Entrypoint == nil {
			input.Entrypoint = previous.Entrypoint
		}
		if input.ExtraDataPaths == nil {
			input.ExtraDataPaths = previous.ExtraDataPaths
		}
		if input.StartupTimeoutSeconds == 0 {
			input.StartupTimeoutSeconds = previous.StartupTimeoutSeconds
		}
		if input.EnvPatch != nil {
			if input.ReplaceEnv || len(input.Env) != 0 {
				return a, invalid("逐项修改与整体替换环境变量不能同时使用")
			}
			input.Env, err = patchEnvironment(previous.Env, input.EnvPatch)
			if err != nil {
				return a, err
			}
		} else if !input.ReplaceEnv {
			input.Env = previous.Env
		}
		if !local && !input.ClearRegistry && input.Registry == nil && registryHost(input.Image) == registryHost(previous.Image) {
			input.Registry = previous.Registry
		}
		if input.Slug != "" && input.Slug != a.Slug {
			return a, invalid("应用标识创建后不可修改")
		}
	}
	input.Name = strings.TrimSpace(input.Name)
	if utf8.RuneCountInString(input.Name) < 1 || utf8.RuneCountInString(input.Name) > 100 || !ValidSlug(a.Slug) {
		return a, invalid("名称须为 1–100 字符，标识须为 1–32 位小写字母、数字或连字符")
	}
	if input.ClearRegistry {
		input.Registry = nil
	}
	if err := input.Spec.validate(input.Empty); err != nil {
		return a, err
	}
	input.StartupTimeoutSeconds = int(input.Spec.StartupTimeout() / time.Second)
	if input.Empty {
		a.Status = "empty"
	} else {
		a.Status = "pending"
		if err := s.runtime.Health(ctx); err != nil {
			return a, ErrUnavailable
		}
		if err := s.guard.Check(2 * MaxImageBytes); err != nil {
			return a, invalid("磁盘可用空间不足，已暂停部署")
		}
	}
	var err error
	a.Sealed, err = seal(s.secret, a.ID, input.Spec)
	if err != nil {
		return a, err
	}
	a.Name, a.MemoryMiB, a.Image, a.CPUs = input.Name, input.MemoryMiB, input.Image, input.CPUs
	if archive != nil {
		if !local || s.stageArchive(uploadID, archive) != nil {
			return a, ErrUnavailable
		}
	}
	if err = s.store.SaveApp(ctx, a, actor, create); err != nil {
		if archive != nil && (errors.Is(err, ErrBusy) || errors.Is(err, ErrQuota) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrInvalid)) {
			s.releaseArchive(input.Image)
		}
		return a, err
	}
	return s.Get(ctx, a.ID, actor)
}

// Queue 检查持久化代次并排队，不把长操作交给浏览器连接。
func (s *Service) Queue(ctx context.Context, id string, actor Actor, action string, generation int64) (App, error) {
	s.imageMu.RLock()
	defer s.imageMu.RUnlock()
	if action == "cancel" {
		return s.Cancel(ctx, id, actor, generation)
	}
	switch action {
	case "start", "stop", "restart", "delete":
	default:
		return App{}, invalid("应用操作无效")
	}
	current, err := s.Get(ctx, id, actor)
	if err != nil {
		return App{}, err
	}
	if generation != current.Generation || current.Status == "pending" || current.Status == "deploying" {
		return App{}, ErrBusy
	}
	if current.Image == "" && action != "delete" {
		return App{}, invalid("请先部署镜像")
	}
	if _, local := ArchiveID(current.Image); local && (action == "start" || action == "restart") && !ValidImageID(current.ImageID) {
		return App{}, invalid("尚无可启动的镜像，请重新上传镜像包")
	}
	if current.Image != "" && s.runtime.Health(ctx) != nil {
		return App{}, ErrUnavailable
	}
	a, err := s.store.QueueApp(ctx, id, actor, action, generation)
	if err != nil {
		return a, err
	}
	return s.view(a)
}

// State 只检查已授权应用的容器状态，不泄漏 Docker 的完整 inspect。
func (s *Service) State(ctx context.Context, a App) (Result, error) {
	if a.Status == "empty" || (a.Image == "" && a.ContainerID == "" && (a.Action == "delete" || a.Status == "error")) {
		return Result{}, ErrNotFound
	}
	return s.runtime.State(ctx, a.ID, a.ContainerID)
}

// Logs 返回有界日志，并额外遮盖平台保存的敏感配置值。
func (s *Service) Logs(ctx context.Context, a App) (string, error) {
	text, err := s.runtime.Logs(ctx, a.ID, a.ContainerID)
	if err != nil {
		return "", err
	}
	spec, err := open(s.secret, a.ID, a.Sealed)
	if err != nil {
		return "", err
	}
	specs := []Spec{spec}
	// 更新期间后台保存候选配置，但日志仍可能来自使用旧配置的容器。
	if a.ActiveSealed != "" && a.ActiveSealed != a.Sealed {
		active, err := open(s.secret, a.ID, a.ActiveSealed)
		if err != nil {
			return "", err
		}
		specs = append(specs, active)
	}
	return RedactLog(text, specs...), nil
}

// Resolve 为公开应用域名查询目标，结果不经过后台会话鉴权。
func (s *Service) Resolve(ctx context.Context, slug string) (Route, error) {
	if !ValidSlug(slug) {
		return Route{}, ErrNotFound
	}
	return s.store.AppRoute(ctx, slug)
}

// Run 启动时恢复任务；空闲时修复迁移后丢失的已运行容器。
func (s *Service) Run(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		recoverCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := s.store.RecoverApps(recoverCtx)
		cancel()
		if err == nil {
			break
		}
		slog.Error("recover app queue", "error", err)
		if !waitWorkerRetry(ctx) {
			return
		}
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	lastReconcile := time.Time{}
	completed := make(map[string]int64)
	for {
		if ctx.Err() != nil {
			return
		}
		a, err := s.store.ClaimApp(ctx)
		if err == nil {
			if s.execute(ctx, a) {
				completed[a.ID] = a.Generation
			}
			continue
		}
		if !errors.Is(err, ErrNotFound) {
			slog.Error("claim app operation", "error", err)
		} else if len(completed) > 0 {
			s.retireImages(ctx, completed)
			clear(completed)
		}
		if time.Since(lastReconcile) > time.Minute {
			s.reconcile(ctx)
			lastReconcile = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// execute 仅在部署成功且结果已落库时允许后续回收镜像。
func (s *Service) execute(ctx context.Context, a App) bool {
	started := time.Now()
	spec, err := open(s.secret, a.ID, a.Sealed)
	result := Result{ContainerID: a.ContainerID, ImageID: a.ImageID, State: "unknown"}
	if err == nil && spec.Image == "" {
		if a.Action != "delete" || a.ContainerID != "" || a.ImageID != "" || a.ActiveSealed != "" {
			err = invalid("请先部署镜像")
		}
	} else if err == nil {
		a.MemoryMiB = spec.MemoryMiB
		var limits LimitsView
		limits, err = s.Limits(ctx)
		if err == nil {
			// 运行器先结束任务，额外一分钟用于恢复旧容器并返回明确错误。
			task, cancel := context.WithTimeoutCause(ctx, OperationTimeout(a.Action)+time.Minute, ErrOperationTimeout)
			pinned := a.ImageID
			if _, local := ArchiveID(spec.Image); local && a.Action == "deploy" {
				// 上传新包时旧版编号仅用于失败恢复，不能误作本次候选镜像。
				if active, e := open(s.secret, a.ID, a.ActiveSealed); e != nil || active.Image != spec.Image {
					pinned = ""
				}
			}
			result, err = s.runtime.Operate(task, Operation{ID: a.ID, Generation: a.Generation, Action: a.Action, Spec: spec, ImageID: pinned, RollbackImageID: a.RollbackImageID, Limits: &limits.Limits})
			if cause := context.Cause(task); cause != nil {
				err = cause
			}
			cancel()
		}
	}
	if ctx.Err() != nil {
		return false
	}
	message := ""
	if err != nil {
		message = RedactLog(fmt.Sprint(err), spec)
		if result.ContainerID == "" {
			result.ContainerID = a.ContainerID
			result.ImageID = a.ImageID
		}
		// 更新失败恢复原有配置，保留运行器已回退的旧容器。
		if previous := a.recoveryConfig(); a.Action == "deploy" && previous != "" {
			a.Sealed = previous
			if old, openErr := open(s.secret, a.ID, previous); openErr == nil {
				message = RedactLog(fmt.Sprint(err), spec, old)
				a.MemoryMiB = old.MemoryMiB
				if old.Image == "" {
					result.ContainerID, result.ImageID = "", ""
				}
			}
		}
	} else if a.Action == "deploy" || a.Action == "start" {
		a.ActiveSealed = a.Sealed
	}
	// 容器操作已完成；数据库短暂不可用时只重试提交同一结果。
	for {
		finish, cancel := context.WithTimeout(ctx, 10*time.Second)
		saveErr := s.store.CompleteApp(finish, a, result, message)
		cancel()
		if saveErr == nil {
			break
		}
		slog.Error("complete app operation", "id", a.ID, "error", saveErr)
		if !waitWorkerRetry(ctx) {
			return false
		}
	}
	if a.Action == "deploy" {
		s.releaseArchive(spec.Image)
	}
	event := activity.Event{ID: uuid.NewString(), CreatedAt: started.UTC(), Action: "app-" + a.Action, Actor: a.ActorEmail, ActorID: a.ActorID, ProjectOwnerID: a.OwnerID, Slug: a.Slug, Status: "succeeded", Message: "应用操作已完成", DurationMS: time.Since(started).Milliseconds()}
	if err != nil {
		event.Status, event.Message = "failed", message
	}
	if s.activity != nil {
		if logErr := s.activity.Append(event); logErr != nil {
			slog.Error("append app activity", "error", logErr)
		}
	}
	return a.Action == "deploy" && err == nil && result.State == "running" && ValidImageID(result.ImageID)
}

// waitWorkerRetry 等待短暂数据库故障恢复，并在关闭时立即退出，避免失败忙循环。
func waitWorkerRetry(ctx context.Context) bool {
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}

// reconcile 仅重建数据库仍要求运行的丢失容器，不启动用户主动停止的应用。
func (s *Service) reconcile(ctx context.Context) {
	values, err := s.store.Apps(ctx, Actor{Admin: true})
	if err != nil {
		return
	}
	for _, a := range values {
		if a.Status != "ready" || a.ContainerID == "" {
			continue
		}
		result, err := s.runtime.State(ctx, a.ID, a.ContainerID)
		if errors.Is(err, ErrNotFound) || err == nil && result.State == "missing" {
			_, _ = s.store.QueueApp(ctx, a.ID, Actor{ID: a.OwnerID, Email: a.OwnerEmail, Admin: true}, "start", a.Generation)
		}
	}
}

// registryHost 为未带域名的 Docker Hub 地址返回统一仓库标识。
func registryHost(image string) string {
	head, _, found := strings.Cut(image, "/")
	if found && (strings.ContainsAny(head, ".:") || head == "localhost") {
		return head
	}
	return "https://index.docker.io/v1/"
}
