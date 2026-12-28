package dockerrunner

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"stacknest/server/internal/containerapp"
)

// networkName 为每个应用创建独立、不可冲突的 Docker 私有网络。
func (r *Runner) networkName(id string) string { return "stacknest-app-" + r.instance + "-" + id }

// ensureNetwork 保留应用独立网络，仅在宿主规则就绪时开启受控公网出站。
func (r *Runner) ensureNetwork(ctx context.Context, id string) error {
	if err := r.checkEgress(); err != nil {
		return err
	}
	name := r.networkName(id)
	internal := r.egressFile == ""
	options := map[string]string{}
	if !internal {
		options["com.docker.network.bridge.name"] = r.bridgeName(id)
	}
	var value struct {
		Driver   string
		Internal bool
		Labels   map[string]string
		Options  map[string]string
	}
	err := r.engine.call(ctx, "GET", "/networks/"+name, nil, &value)
	if errors.Is(err, errMissing) {
		err = r.engine.call(ctx, "POST", "/networks/create", map[string]any{"Name": name, "Driver": "bridge", "Internal": internal, "Options": options, "Labels": map[string]string{instanceLabel: r.instance, appLabel: id}}, nil)
	} else if err == nil && (value.Driver != "bridge" || value.Internal != internal || (!internal && value.Options["com.docker.network.bridge.name"] != r.bridgeName(id)) || value.Labels[instanceLabel] != r.instance || value.Labels[appLabel] != id) {
		return errors.New("应用网络归属或隔离配置异常")
	}
	if err != nil {
		return err
	}
	self, err := r.engine.inspect(ctx, r.selfID)
	if err != nil {
		return err
	}
	if _, ok := self.NetworkSettings.Networks[name]; ok {
		return nil
	}
	payload := map[string]any{"Container": r.selfID}
	if !internal {
		// 应用网关优先级低于平台网络，避免运行器拉镜像的默认出口被改变。
		payload["EndpointConfig"] = map[string]any{"GwPriority": -1}
	}
	return r.engine.call(ctx, "POST", "/networks/"+name+"/connect", payload, nil)
}

// ensureMountDirectory 只初始化真实目录，更新时保留应用自己调整过的权限。
func ensureMountDirectory(dir string, mode os.FileMode) error {
	if err := os.Mkdir(dir, mode); err == nil {
		return os.Chmod(dir, mode)
	} else if !os.IsExist(err) {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("应用数据目录状态异常")
	}
	return nil
}

// bind 保留历史主目录，附加目录按容器路径独立存储，全部共用应用配额。
func (r *Runner) bind(id string, spec containerapp.Spec) ([]map[string]any, error) {
	if !containerapp.ValidID(id) {
		return nil, errors.New("应用编号无效")
	}
	targets := spec.DataPaths()
	if len(targets) == 0 {
		return nil, nil
	}
	root := filepath.Join(r.dataDir, "apps")
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	base := filepath.Join(root, id)
	if err := ensureMountDirectory(base, 0700); err != nil {
		return nil, err
	}
	dir := filepath.Join(base, "data")
	if err := ensureMountDirectory(dir, 0777); err != nil {
		return nil, err
	}
	if len(targets) > 1 {
		if err := ensureMountDirectory(filepath.Join(base, "volumes"), 0700); err != nil {
			return nil, err
		}
	}
	if r.quota != nil {
		if err := r.quota.Ensure(id, dir); err != nil {
			return nil, err
		}
	}
	mounts := make([]map[string]any, 0, len(targets))
	for i, target := range targets {
		name := "data"
		if i > 0 {
			name = filepath.Join("volumes", fmt.Sprintf("%x", sha256.Sum256([]byte(target))))
			if err := ensureMountDirectory(filepath.Join(base, name), 0777); err != nil {
				return nil, err
			}
		}
		mounts = append(mounts, map[string]any{"Type": "bind", "Source": filepath.Join(r.source, "apps", id, name), "Target": target})
	}
	return mounts, nil
}

// deleteNetwork 只清理经过标签确认的网络，不断开平台的 Compose 网络。
func (r *Runner) deleteNetwork(ctx context.Context, id string) error {
	name := r.networkName(id)
	var value struct{ Labels map[string]string }
	err := r.engine.call(ctx, "GET", "/networks/"+name, nil, &value)
	if errors.Is(err, errMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	if value.Labels[instanceLabel] != r.instance || value.Labels[appLabel] != id {
		return errors.New("应用网络归属异常")
	}
	self, err := r.engine.inspect(ctx, r.selfID)
	if err != nil {
		return err
	}
	if _, ok := self.NetworkSettings.Networks[name]; ok {
		if err = r.engine.call(ctx, "POST", "/networks/"+name+"/disconnect", map[string]any{"Container": r.selfID, "Force": false}, nil); err != nil {
			return err
		}
	}
	return r.engine.call(ctx, "DELETE", "/networks/"+url.PathEscape(name), nil, nil)
}
