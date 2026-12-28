package dockerrunner

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"stacknest/server/internal/containerapp"
	"strconv"
	"strings"
	"time"
)

type imageConfig struct{ Volumes, ExposedPorts map[string]any }

// metadata 仅建议有效 TCP 端口，按固定顺序展示镜像声明。
func (v imageInfo) metadata() containerapp.ImageMetadata {
	data := containerapp.ImageMetadata{OS: v.Os, Architecture: v.Architecture, SizeBytes: v.Size, Ports: []int{}, Volumes: []string{}}
	for name := range v.Config.ExposedPorts {
		port, proto, found := strings.Cut(name, "/")
		if found && proto != "tcp" {
			continue
		}
		if p, err := strconv.Atoi(port); err == nil && p > 0 && p <= 65535 {
			data.Ports = append(data.Ports, p)
		}
	}
	for dir := range v.Config.Volumes {
		data.Volumes = append(data.Volumes, dir)
	}
	slices.Sort(data.Ports)
	data.Ports = slices.Compact(data.Ports)
	slices.Sort(data.Volumes)
	return data
}

// handleInspectImage 复用部署锁与磁盘检查，限制预检占用运行器的时间。
func (r *Runner) handleInspectImage(w http.ResponseWriter, req *http.Request) {
	var input containerapp.InspectRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, req.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil {
		respond(w, 400, map[string]string{"error": "检查参数无效"})
		return
	}
	spec, err := input.Spec()
	if err != nil {
		respond(w, 400, map[string]string{"error": "仓库地址或凭据无效"})
		return
	}
	if !r.mu.TryLock() {
		respond(w, 409, map[string]string{"error": containerapp.ErrBusy.Error()})
		return
	}
	defer r.mu.Unlock()
	if r.frozen {
		respond(w, 409, map[string]string{"error": containerapp.ErrBusy.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), 90*time.Second)
	defer cancel()
	v, err := r.fetchRegistry(ctx, spec, "")
	for dir := range v.Config.Volumes {
		if len(dir) > 4096 || !strings.HasPrefix(dir, "/") || strings.ContainsAny(dir, "\r\n") {
			respond(w, 400, map[string]string{"error": "数据卷路径无效"})
			return
		}
	}
	if err != nil || len(v.Config.Volumes) > 64 || len(v.Config.ExposedPorts) > 128 {
		respond(w, 400, map[string]string{"error": "无法检查该镜像"})
		return
	}
	respond(w, 200, v.metadata())
}
