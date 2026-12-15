package dockerrunner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"

	"stacknest/server/internal/containerapp"
)

var errImport = errors.New("Docker 导入失败，请检查镜像包格式和服务器磁盘空间")

// inspectImage 只按服务端生成的隔离标签或已确认的完整镜像 ID 读取。
func (r *Runner) inspectImage(ctx context.Context, ref string) (imageInfo, error) {
	var info imageInfo
	err := r.engine.call(ctx, "GET", "/images/"+url.PathEscape(ref)+"/json", nil, &info)
	if err != nil {
		return info, err
	}
	if !containerapp.ValidImageID(info.ID) {
		return info, errImport
	}
	return info, nil
}

// loadArchive 配置变更使用已部署的不可变 ID。新包必须完整验证，绝不降级为仓库拉取。
func (r *Runner) loadArchive(ctx context.Context, spec containerapp.Spec, id, pinned string) (imageInfo, error) {
	r.stage(ctx, "verifying")
	missing := errors.New("服务器上没有该镜像，请在更新应用时重新上传镜像包")
	if pinned != "" {
		if !containerapp.ValidImageID(pinned) {
			return imageInfo{}, missing
		}
		info, err := r.inspectImage(ctx, pinned)
		if err != nil || info.ID != pinned {
			return imageInfo{}, missing
		}
		return info, r.validateImage(info, spec)
	}
	name := filepath.Join(r.dataDir, "app-imports", id+".tar")
	stat, err := os.Lstat(name)
	if err != nil || !stat.Mode().IsRegular() {
		return imageInfo{}, missing
	}
	f, err := os.Open(name)
	if err != nil {
		return imageInfo{}, missing
	}
	defer f.Close()
	if opened, e := f.Stat(); e != nil || !os.SameFile(stat, opened) {
		return imageInfo{}, missing
	}
	image, err := r.readSavedImage(ctx, f, stat.Size(), spec)
	if err != nil {
		return imageInfo{}, err
	}
	if err = r.guard.Check(2 * containerapp.MaxImageBytes); err != nil {
		return imageInfo{}, errPullDisk
	}
	tag := containerapp.ArchiveTag(id)
	if found, e := r.inspectImage(ctx, tag); e == nil {
		record, ok := r.catalogEntry(found.ID)
		if !ok || record.Reference != spec.Image {
			return imageInfo{}, errImport
		}
		return found, r.validateImage(found, spec)
	} else if !errors.Is(e, errMissing) {
		return imageInfo{}, errImport
	}
	before := r.localImageIDs(ctx)
	if before == nil {
		return imageInfo{}, errImport
	}
	// 经典存储以配置摘要为 ID。同一内容无需重复导入，也不接管已有镜像的清理权限。
	if before[image.id] {
		found, e := r.inspectImage(ctx, image.id)
		if e != nil || found.ID != image.id {
			return imageInfo{}, errImport
		}
		return found, r.validateImage(found, spec)
	}
	r.stage(ctx, "importing")
	if err = r.sendArchive(ctx, image, tag); err != nil {
		return imageInfo{}, err
	}
	loaded, err := r.inspectImage(ctx, tag)
	if err != nil {
		return imageInfo{}, errImport
	}
	r.recordPulledImage(loaded, spec.Image, before)
	return loaded, r.validateImage(loaded, spec)
}

// sendArchive 以管道输出重新生成的清单和已校验的层，Docker 提前关闭也会回收写协程。
func (r *Runner) sendArchive(ctx context.Context, image savedImage, tag string) error {
	reader, writer := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := image.write(ctx, writer, tag, r.guard)
		_ = writer.CloseWithError(err)
		done <- err
	}()
	resp, err := r.engine.request(ctx, "POST", "/images/load?quiet=1", reader, map[string]string{"Content-Type": "application/x-tar"})
	_ = reader.Close()
	sent := <-done
	if err != nil {
		return errImport
	}
	defer resp.Body.Close()
	if sent != nil {
		return errImport
	}
	// Docker 也会用 HTTP 200 携带失败事件。错误正文可能含原镜像配置，不向外透传。
	body := &io.LimitedReader{R: resp.Body, N: 1 << 20}
	decoder := json.NewDecoder(body)
	for {
		var event struct {
			Error       string
			ErrorDetail *struct{ Message string }
		}
		err = decoder.Decode(&event)
		if err == io.EOF && body.N > 0 {
			return nil
		}
		if err != nil || event.Error != "" || event.ErrorDetail != nil {
			return errImport
		}
	}
}
