package dockerrunner

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"stacknest/server/internal/containerapp"
	"strings"
)

// imageInfo 只读取大小、平台及镜像声明的卷。
type imageInfo struct {
	ID               string `json:"Id"`
	Size             int64
	Os, Architecture string
	Config           imageConfig
}

// deploymentImage 回退仅使用确认过的本机内容编号，缺失时禁止重新拉取同名标签。
func (r *Runner) deploymentImage(ctx context.Context, op containerapp.Operation) (imageInfo, error) {
	if id := op.RollbackImageID; id != "" {
		var image imageInfo
		r.stage(ctx, "verifying")
		if op.Action != "deploy" || !containerapp.ValidImageID(id) {
			return image, errors.New("回退镜像编号无效")
		}
		if err := r.engine.call(ctx, "GET", "/images/"+url.PathEscape(id)+"/json", nil, &image); err != nil || image.ID != id {
			return image, errors.New("无法读取本机保留的上一版镜像，请确认镜像仍可用")
		}
		return image, r.validateImage(image, op.Spec)
	}
	pinned := ""
	if _, local := containerapp.ArchiveID(op.Spec.Image); local || op.Action == "start" || op.Action == "restart" {
		pinned = op.ImageID
	}
	return r.pull(ctx, op.Spec, pinned)
}

// pull 在拉取期间持续检查 Docker 文件系统，错误消息不携带仓库凭据。
func (r *Runner) pull(ctx context.Context, spec containerapp.Spec, pinned string) (value imageInfo, pullErr error) {
	if id, ok := containerapp.ArchiveID(spec.Image); ok {
		return r.loadArchive(ctx, spec, id, pinned)
	}
	value, err := r.fetchRegistry(ctx, spec, pinned)
	if err != nil {
		return value, err
	}
	return value, r.validateImage(value, spec)
}

// fetchRegistry 预检也必须实际向仓库请求，避免从本地缓存读取未授权的私有镜像。
func (r *Runner) fetchRegistry(ctx context.Context, spec containerapp.Spec, pinned string) (value imageInfo, pullErr error) {
	r.stage(ctx, "pulling")
	if pinned != "" && strings.HasPrefix(pinned, "sha256:") && len(pinned) == 71 {
		if err := r.engine.call(ctx, "GET", "/images/"+url.PathEscape(pinned)+"/json", nil, &value); err == nil {
			r.stage(ctx, "verifying")
			return value, nil
		}
	}
	if err := r.guard.Check(2 * containerapp.MaxImageBytes); err != nil {
		return value, errPullDisk
	}
	task, progress, cancel := watchPull(ctx, func() error { return r.guard.Check(128 << 20) })
	defer func() {
		if cause := context.Cause(task); cause != nil {
			pullErr = cause
		}
		cancel()
	}()
	before := r.localImageIDs(task)
	headers := map[string]string{}
	if spec.Registry != nil {
		head, _, found := strings.Cut(spec.Image, "/")
		host := "https://index.docker.io/v1/"
		if found && strings.ContainsAny(head, ".:") {
			host = head
		}
		raw, _ := json.Marshal(map[string]string{"username": spec.Registry.Username, "password": spec.Registry.Password, "serveraddress": host})
		headers["X-Registry-Auth"] = base64.URLEncoding.EncodeToString(raw)
	}
	response, err := r.engine.request(task, "POST", "/images/create?fromImage="+url.QueryEscape(spec.Image), nil, headers)
	if err != nil {
		return value, errors.New("镜像拉取失败，请检查镜像地址、仓库权限与网络")
	}
	defer response.Body.Close()
	decoder := json.NewDecoder(response.Body)
	layers := map[string]pullLayer{}
	activity := pullActivity{}
	for {
		var event pullEvent
		if err = decoder.Decode(&event); err == io.EOF {
			break
		} else if err != nil {
			return value, errors.New("镜像拉取中断，请检查仓库连接后重试")
		}
		if activity.observe(event) {
			progress()
		}
		current, total := recordPull(layers, event)
		r.download(ctx, current, total)
		if event.Error != "" {
			return value, errors.New("镜像拉取失败，请确认 Linux 镜像、服务器架构和仓库权限")
		}
	}
	if cause := context.Cause(task); cause != nil {
		return value, cause
	}
	r.stage(ctx, "verifying")
	if err = r.engine.call(task, "GET", "/images/"+url.PathEscape(spec.Image)+"/json", nil, &value); err != nil {
		return value, err
	}
	r.recordPulledImage(value, spec.Image, before)
	return value, nil
}

// validateImage 禁止隐式匿名数据卷，并限制拉取后的镜像体积。
func (r *Runner) validateImage(value imageInfo, spec containerapp.Spec) error {
	if value.Size > containerapp.MaxImageBytes {
		return fmt.Errorf("镜像解压后超过 %d GiB，暂不部署", containerapp.MaxImageBytes>>30)
	}
	if value.Os != "linux" || value.Architecture != "amd64" {
		return errors.New("当前服务器需要 Linux amd64 镜像")
	}
	for dir := range value.Config.Volumes {
		if !slices.Contains(spec.DataPaths(), dir) {
			return errors.New("请为镜像声明的每个数据卷配置对应的持久化目录")
		}
	}
	return nil
}
