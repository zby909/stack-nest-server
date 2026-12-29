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

const maxAppImageBytes int64 = 2 << 30

// validAppArchiveFile 让预检和上传使用相同的文件类型、扩展名和大小限制。
func validAppArchiveFile(name string, stat os.FileInfo) bool {
	return stat.Mode().IsRegular() && strings.EqualFold(filepath.Ext(name), ".tar") && stat.Size() > 0 && stat.Size() <= maxAppImageBytes && len(name) <= 200
}

// UploadApplication 在原基线上先检查再传片，已经提交的同一请求仍可按原基线取回回执。
func (c *Client) UploadApplication(ctx context.Context, file string, expected int64, requestID string, progress io.Writer) (Application, error) {
	return c.uploadApplication(ctx, file, expected, requestID, progress, "")
}

// uploadApplication 配置只随最终提交发送，分片会话不保存配置内容。
func (c *Client) uploadApplication(ctx context.Context, file string, expected int64, requestID string, progress io.Writer, configFile string) (Application, error) {
	f, stat, err := openAppArchive(file)
	if err != nil {
		return Application{}, err
	}
	defer f.Close()
	name := filepath.Base(file)
	current, err := c.Application(ctx, 0)
	if err != nil {
		return Application{}, err
	}
	if !current.CanUploadImage {
		return Application{}, errors.New("当前应用或 Token 不支持 --file。请使用允许上传镜像包的 Token，或在有仓库权限时改用 --image")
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
	patch, err := current.preparePatch(configFile, current.Generation != expected)
	if err != nil {
		return Application{}, err
	}
	// 显式 request-id 在原代次也可能创建新上传。只有已前进一代的回执重试跳过扫描。
	if current.Generation == expected {
		if err := c.checkBeforeUpload(ctx, current, f, stat, progress); err != nil {
			return Application{}, err
		}
	}
	h := sha256.New()
	n, err := storage.Copy(ctx, nil, h, io.NewSectionReader(f, 0, stat.Size()), 0)
	if err != nil {
		return Application{}, err
	}
	if n != stat.Size() || !archiveUnchanged(f, stat) {
		return Application{}, errors.New("镜像包在计算摘要期间发生变化，未上传")
	}
	digest := hex.EncodeToString(h.Sum(nil))
	if requestID == "" {
		parts := []any{c.BaseURL, c.Token, current.AppID, expected, name, digest}
		if patch != nil {
			parts = append(parts, patch)
		}
		identity, _ := json.Marshal(parts)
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
	// 代次已前进时只允许取回原回执，不能按旧基线开启或续传未完成的分片。
	if current.Generation != expected && status.Offset != stat.Size() {
		return Application{}, errors.New("应用代次已变化，未找到完整上传回执，请核对原请求")
	}
	if err = c.sendChunks(ctx, f, meta, &status, progress); err != nil {
		return Application{}, fmt.Errorf("镜像包传输中断，使用原文件和 --expected-generation %d --request-id %s 继续：%w", expected, requestID, err)
	}
	return c.submitApplication(ctx, current.AppID, "", requestID, expected, requestID, patch)
}
