package deployclient

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

type checkedImage struct {
	OS           string   `json:"os"`
	Architecture string   `json:"architecture"`
	Ports        []int    `json:"ports"`
	Volumes      []string `json:"volumes"`
	SizeBytes    int64    `json:"sizeBytes"`
}

type checkManifest struct {
	Config string
	Layers []string
}

// readCheckManifest 和 Runner 一样按清单引用的普通文件定位配置和层，不依赖导出器的命名习惯。
func readCheckManifest(src io.ReaderAt, parts map[string]checkPart) (checkManifest, error) {
	var entries []checkManifest
	if !parts["manifest.json"].decode(src, &entries) || len(entries) != 1 {
		return checkManifest{}, errCheckArchive
	}
	entry := entries[0]
	if entry.Config == "manifest.json" || parts[entry.Config].size == 0 || len(entry.Layers) > 125 {
		return checkManifest{}, errCheckArchive
	}
	// OCI 可能多次引用同一 blob。外层同名文件已被拒绝，层大小仍按每次引用累计。
	for _, name := range entry.Layers {
		if name == "manifest.json" || name == entry.Config || parts[name].size == 0 {
			return checkManifest{}, errCheckArchive
		}
	}
	return entry, nil
}

// readCheckConfig 只提取平台、TCP 端口和卷路径，层摘要和镜像完整性由 Runner 最终校验。
func readCheckConfig(src io.ReaderAt, part checkPart, layers []string) (checkedImage, error) {
	var cfg struct {
		OS, Architecture string
		Config           struct {
			Volumes, ExposedPorts map[string]json.RawMessage
		}
		RootFS struct {
			Type    string
			DiffIDs []string `json:"diff_ids"`
		}
	}
	if !part.decode(src, &cfg) || !checkPlatformName(cfg.OS) || !checkPlatformName(cfg.Architecture) {
		return checkedImage{}, errCheckArchive
	}
	// 空层也必须声明 rootfs.type。相同文件不能同时对应不同的未压缩摘要。
	if cfg.RootFS.Type != "layers" || len(cfg.RootFS.DiffIDs) != len(layers) {
		return checkedImage{}, errCheckArchive
	}
	digests := make(map[string]string, len(layers))
	for i, name := range layers {
		id := cfg.RootFS.DiffIDs[i]
		hash, ok := strings.CutPrefix(id, "sha256:")
		if !ok || len(hash) != 64 || hash != strings.ToLower(hash) {
			return checkedImage{}, errCheckLayer
		}
		if _, err := hex.DecodeString(hash); err != nil {
			return checkedImage{}, errCheckLayer
		}
		if previous, seen := digests[name]; seen && previous != id {
			return checkedImage{}, errCheckLayer
		}
		digests[name] = id
	}
	if len(cfg.Config.Volumes) > 128 || len(cfg.Config.ExposedPorts) > 128 {
		return checkedImage{}, errCheckArchive
	}
	image := checkedImage{OS: cfg.OS, Architecture: cfg.Architecture, Ports: []int{}, Volumes: []string{}}
	for dir := range cfg.Config.Volumes {
		if len(dir) > 4096 || !path.IsAbs(dir) || strings.Contains(dir, "\\") || strings.ContainsFunc(dir, unicode.IsControl) {
			return checkedImage{}, errCheckArchive
		}
		image.Volumes = append(image.Volumes, dir)
	}
	for key := range cfg.Config.ExposedPorts {
		port, protocol, found := strings.Cut(key, "/")
		if found && !strings.EqualFold(protocol, "tcp") {
			continue
		}
		n, err := strconv.ParseUint(port, 10, 16)
		if err == nil && n > 0 && len(port) <= 5 {
			image.Ports = append(image.Ports, int(n))
		}
	}
	slices.Sort(image.Ports)
	image.Ports = slices.Compact(image.Ports)
	slices.Sort(image.Volumes)
	return image, nil
}

// checkPlatformName 限制可显示的平台标识，避免把任意配置文本写到终端。
func checkPlatformName(value string) bool {
	if len(value) == 0 || len(value) > 64 {
		return false
	}
	for _, c := range value {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

// decode 先限制单份元数据、嵌套深度和节点数，再按白名单解析，避免大数组放大内存占用。
func (part checkPart) decode(src io.ReaderAt, dest any) bool {
	if part.size <= 0 || part.size > checkJSONLimit {
		return false
	}
	data := make([]byte, part.size)
	if _, err := src.ReadAt(data, part.offset); err != nil || !utf8.Valid(data) {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	budget := 32768
	return uniqueCheckJSON(decoder, 0, &budget) && json.Unmarshal(data, dest) == nil
}

// uniqueCheckJSON 拒绝重复键及同一结构字段的大小写别名，保留 Linux 路径本身的大小写语义。
func uniqueCheckJSON(decoder *json.Decoder, depth int, budget *int) bool {
	if depth > 64 || *budget == 0 {
		return false
	}
	*budget--
	token, err := decoder.Token()
	if err != nil {
		return false
	}
	delim, nested := token.(json.Delim)
	if !nested {
		return true
	}
	seen := make(map[string]bool)
	for decoder.More() {
		if delim == '{' {
			raw, err := decoder.Token()
			key, ok := raw.(string)
			if err != nil || !ok {
				return false
			}
			// 清单项、配置及 rootfs 均在前两级。更深的 Labels 等映射允许键仅大小写不同。
			if depth <= 1 {
				switch upper := strings.ToUpper(key); upper {
				case "CONFIG", "LAYERS", "OS", "ARCHITECTURE", "ROOTFS", "DIFF_IDS", "TYPE", "VOLUMES", "EXPOSEDPORTS":
					key = upper
				}
			}
			if seen[key] {
				return false
			}
			seen[key] = true
		}
		if !uniqueCheckJSON(decoder, depth+1, budget) {
			return false
		}
	}
	_, err = decoder.Token()
	return err == nil
}
