package deployclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"time"

	"github.com/google/uuid"
)

const appAPIPrefix = "/api/app-deploy/v1/"

// Application 是自动部署任务的安全摘要，不含运行环境和仓库凭据。
type Application struct {
	ExtraDataPaths []string `json:"extraDataPaths,omitempty"`
	CanConfigure   bool     `json:"canConfigure"`
	CanUploadImage bool     `json:"canUploadImage"`
	CanDeployImage *bool    `json:"canDeployImage,omitempty"`
	Port           int      `json:"port,omitempty"`
	DataPath       string   `json:"dataPath,omitempty"`
	HealthPath     string   `json:"healthPath,omitempty"`
	AppID          string   `json:"appId"`
	Slug           string   `json:"slug"`
	Name           string   `json:"name"`
	Image          string   `json:"image"`
	Generation     int64    `json:"generation"`
	Status         string   `json:"status"`
	Stage          string   `json:"stage,omitempty"`
	URL            string   `json:"url"`
	Error          string   `json:"error,omitempty"`
	Canceled       bool     `json:"canceled,omitempty"`
}

// Application 查询唯一绑定的应用，可要求代次一致，防止跟随另一个部署任务。
func (c *Client) Application(ctx context.Context, generation int64) (Application, error) {
	path := appAPIPrefix + "app"
	if generation > 0 {
		path += "?generation=" + url.QueryEscape(strconv.FormatInt(generation, 10))
	}
	var value Application
	err := c.retry(ctx, func() error { return c.requestEndpoint(ctx, "GET", path, nil, nil, &value) })
	if err == nil && (value.AppID == "" || value.Slug == "" || value.Generation < 1 || generation > 0 && value.Generation != generation) {
		err = errors.New("应用响应不完整或部署任务已变化")
	}
	return value, err
}

// DeployApplication 有界重试使用同一请求编号及基线，不重新查询后盲目覆盖新版本。
func (c *Client) DeployApplication(ctx context.Context, image string, expected int64, requestID string) (Application, error) {
	return c.deployApplication(ctx, image, expected, requestID, "")
}

// deployApplication 按原基线检查配置，只有明确的下一代回执重试跳过合并。
func (c *Client) deployApplication(ctx context.Context, image string, expected int64, requestID, configFile string) (Application, error) {
	current, err := c.Application(ctx, 0)
	if err != nil {
		return Application{}, err
	}
	// 旧服务端未返回仓库权限时，只有明确允许上传的凭据能确定为镜像包专用。
	allowed := !current.CanUploadImage
	if current.CanDeployImage != nil {
		allowed = *current.CanDeployImage
	}
	if !allowed {
		if current.CanUploadImage {
			return Application{}, errors.New("此 Token 仅允许用 --file 上传镜像包。要用 --image，请签发允许仓库镜像的 Token")
		}
		return Application{}, errors.New("当前 Token 与应用来源不匹配，请签发允许 --image 的 Token")
	}
	if expected == 0 {
		expected = current.Generation
	}
	if current.Generation != expected && (requestID == "" || current.Generation != expected+1) {
		return Application{}, errors.New("应用代次已变化，请核实后再部署")
	}
	patch, err := current.preparePatch(configFile, current.Generation != expected)
	if err != nil {
		return Application{}, err
	}
	if requestID == "" {
		requestID = uuid.NewString()
	}
	return c.submitApplication(ctx, current.AppID, image, "", expected, requestID, patch)
}

// submitApplication 两种镜像来源共用同一代次和回执检查。
func (c *Client) submitApplication(ctx context.Context, appID, image, uploadID string, expected int64, requestID string, patch json.RawMessage) (Application, error) {
	payload := map[string]any{"image": image, "expectedGeneration": expected, "requestId": requestID}
	if uploadID != "" {
		payload["imageUploadId"] = uploadID
	}
	if patch != nil {
		payload["configPatch"] = patch
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return Application{}, errors.New("无法编码应用部署请求")
	}
	var result Application
	err = c.retry(ctx, func() error { return c.requestEndpoint(ctx, "POST", appAPIPrefix+"deploy", body, nil, &result) })
	if err != nil {
		var api *APIError
		if patch != nil && errors.As(err, &api) {
			// 配置请求的错误正文和响应头可能包含私有输入，保留状态码和安全的重试标识。
			api.Message, api.RequestID = "请核对配置、授权和原代次，重试须使用相同补丁", requestID
		}
		if errors.As(err, &api) && (api.Status == 403 || (uploadID != "" && api.Status == 422)) {
			return Application{}, err
		}
		return result, fmt.Errorf("提交未确认；请先核对应用状态。request-id=%s expected-generation=%d：%w", requestID, expected, err)
	}
	if result.AppID != appID || result.Generation != expected+1 {
		return Application{}, errors.New("应用或任务代次与提交不符，请在后台核实")
	}
	return result, nil
}

// WaitApplication 只等待指定代次；超时或断线不会取消后台任务，也不会误报后续版本成功。
func (c *Client) WaitApplication(ctx context.Context, appID string, generation int64, progress io.Writer) (Application, error) {
	last, reported := "", time.Time{}
	for {
		value, err := c.Application(ctx, generation)
		if err != nil {
			return value, err
		}
		if value.AppID != appID {
			return value, errors.New("应用身份发生变化，已停止等待")
		}
		switch value.Status {
		case "ready":
			return value, nil
		case "empty":
			return value, errors.New("空应用尚未部署镜像，请按 app status 返回的权限用 --file 或 --image 首次部署")
		case "error", "stopped":
			return value, fmt.Errorf("部署未成功（代次 %d）：%s；请在后台查看失败详情", generation, value.Error)
		case "pending", "deploying":
		default:
			return value, errors.New("应用任务状态未知，已停止等待")
		}
		state := value.Status + " " + value.Stage
		if state != last || time.Since(reported) >= time.Minute {
			fmt.Fprintf(progress, "应用 %s · 代次 %d · %s\n", value.Slug, generation, state)
			last, reported = state, time.Now()
		}
		if err = c.Wait(ctx, 4*time.Second); err != nil {
			return value, err
		}
	}
}
