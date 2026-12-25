package deployclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"stacknest/server/internal/resumable"
	"stacknest/server/internal/storage"
)

// UploadApplication 绑定文件、凭据、应用和版本后传片。中断后同一基线和原文件可以继续。
func (c *Client) UploadApplication(ctx context.Context, file string, expected int64, requestID string, progress io.Writer) (Application, error) {
	f, err := os.Open(file)
	if err != nil {
		return Application{}, err
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return Application{}, err
	}
	name := filepath.Base(file)
	if !stat.Mode().IsRegular() || !strings.EqualFold(filepath.Ext(name), ".tar") || stat.Size() < 1 || stat.Size() > 2<<30 || len(name) > 200 {
		return Application{}, errors.New("请选择 docker save 导出的单个 .tar 镜像包，最大 2 GiB，文件名最长 200 字节")
	}
	current, err := c.Application(ctx, 0)
	if err != nil {
		return Application{}, err
	}
	if !current.CanUploadImage {
		return Application{}, errors.New("当前应用或 Token 不支持 --file。请确认服务端支持上传并使用镜像包 Token；仓库 Token 只能用 --image 更新同一仓库")
	}
	if expected == 0 {
		expected = current.Generation
	}
	if current.Generation != expected && (requestID == "" || current.Generation != expected+1) {
		return Application{}, errors.New("应用代次已变化，请核实后再部署")
	}
	if current.Generation == expected && (current.Status == "pending" || current.Status == "deploying") {
		return Application{}, errors.New("应用正在执行任务，请稍后再试")
	}
	h := sha256.New()
	if _, err = storage.Copy(ctx, nil, h, io.LimitReader(f, stat.Size()), 0); err != nil {
		return Application{}, err
	}
	digest := hex.EncodeToString(h.Sum(nil))
	if requestID == "" {
		identity, _ := json.Marshal([]any{c.BaseURL, c.Token, current.AppID, expected, name, digest})
		requestID = uuid.NewHash(sha256.New(), uuid.NameSpaceURL, identity, 8).String()
	}
	if progress != nil {
		fmt.Fprintf(progress, "上传镜像包 %s · request-id=%s expected-generation=%d\n", current.Slug, requestID, expected)
	}
	meta := resumable.Request{Kind: "image", ID: requestID, FileName: name, Size: stat.Size(), SHA256: digest}
	body, _ := json.Marshal(map[string]any{"id": requestID, "expectedGeneration": expected, "fileName": name, "size": stat.Size(), "sha256": digest})
	var status Status
	if err = c.retry(ctx, func() error { return c.requestEndpoint(ctx, "POST", appAPIPrefix+"uploads", body, nil, &status) }); err != nil {
		return Application{}, err
	}
	if err = c.sendChunks(ctx, f, meta, &status, progress); err != nil {
		return Application{}, fmt.Errorf("镜像包传输中断，使用原文件和 --expected-generation %d --request-id %s 继续：%w", expected, requestID, err)
	}
	return c.submitApplication(ctx, current.AppID, "", requestID, expected, requestID)
}
