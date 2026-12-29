package deployclient

import (
	"encoding/json"
	"errors"
	"io"
	"os"

	"stacknest/server/internal/containerapp"
)

// readConfigFile 只读一次私有文件，不把文件路径、解析器错误或补丁内容写入诊断。
func readConfigFile(path string) (containerapp.ConfigPatch, error) {
	bad := errors.New("请提供可读的私有 JSON 配置文件，最大 512 KiB")
	f, err := os.Open(path)
	if err != nil {
		return containerapp.ConfigPatch{}, bad
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() || stat.Size() <= 0 || stat.Size() > containerapp.ConfigJSONLimit {
		return containerapp.ConfigPatch{}, bad
	}
	raw, err := io.ReadAll(io.LimitReader(f, containerapp.ConfigJSONLimit+1))
	if err != nil || int64(len(raw)) != stat.Size() || !archiveUnchanged(f, stat) {
		return containerapp.ConfigPatch{}, bad
	}
	return containerapp.ParseConfigPatch(raw)
}

// preparePatch 使用本次状态中的公开字段预检，隐藏的旧参数与变量由服务端在原基线上合并。
func (a *Application) preparePatch(path string, replay bool) (json.RawMessage, error) {
	if path == "" {
		return nil, nil
	}
	if !a.CanConfigure {
		return nil, containerapp.ErrConfigureDenied
	}
	patch, err := readConfigFile(path)
	if err != nil {
		return nil, err
	}
	// 重取回执时当前配置可能已经改变，不能拿它当作原部署基线。
	if !replay {
		merged, err := patch.Merge(containerapp.Spec{Port: a.Port, HealthPath: a.HealthPath, DataPath: a.DataPath, ExtraDataPaths: a.ExtraDataPaths})
		if err != nil {
			return nil, err
		}
		a.Port, a.HealthPath = merged.Port, merged.HealthPath
		a.DataPath, a.ExtraDataPaths = merged.DataPath, merged.ExtraDataPaths
	}
	return json.Marshal(patch)
}
