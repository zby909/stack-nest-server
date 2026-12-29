package httpserver

import (
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"stacknest/server/internal/containerapp"
	"stacknest/server/internal/deploytoken"
)

const (
	appDeployPrefix       = "/api/app-deploy/v1/"
	registryTokenGuidance = "此 Token 仅允许用 --image。要用 --file，请签发允许上传镜像包的 Token"
)

// tokenAuthenticator 让两类凭据共用传输安全检查，但分别校验目标资源种类。
type tokenAuthenticator interface {
	AuthenticateDeployToken(context.Context, string) (deploytoken.Grant, error)
}

// authenticateDeployment 不读取 Cookie，不记录 Authorization，并对每次请求重新查验凭据。
func (s *Server) authenticateDeployment(w http.ResponseWriter, r *http.Request, store tokenAuthenticator) (deploytoken.Grant, bool) {
	if requestScheme(r) != "https" && !isLoopbackHost(r.Host) {
		writeJSON(w, 403, map[string]string{"error": "自动部署必须通过 HTTPS 或本机隧道访问"})
		return deploytoken.Grant{}, false
	}
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		s.deploymentUnauthorized(w)
		return deploytoken.Grant{}, false
	}
	parts := strings.Fields(values[0])
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		s.deploymentUnauthorized(w)
		return deploytoken.Grant{}, false
	}
	hash, err := deploytoken.Hash(parts[1])
	if err != nil {
		s.deploymentUnauthorized(w)
		return deploytoken.Grant{}, false
	}
	grant, err := store.AuthenticateDeployToken(r.Context(), hash)
	if errors.Is(err, deploytoken.ErrInvalid) {
		s.deploymentUnauthorized(w)
		return grant, false
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "authenticate deployment token", "request_id", requestID(r), "error", err)
		writeJSON(w, 503, map[string]string{"error": "暂时无法验证部署凭据"})
		return grant, false
	}
	return grant, true
}

// appAutomationBoundary 只提供绑定应用的状态与镜像更新，不能调用后台或静态发布 API。
func (s *Server) appAutomationBoundary(next http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+appDeployPrefix+"app", s.automationAppStatus)
	mux.HandleFunc("POST "+appDeployPrefix+"deploy", s.automationAppDeploy)
	mux.HandleFunc("POST "+appDeployPrefix+"uploads", s.createImageUpload)
	mux.HandleFunc("GET "+appDeployPrefix+"uploads/{id}", s.imageUpload)
	mux.HandleFunc("PATCH "+appDeployPrefix+"uploads/{id}", s.imageUpload)
	mux.HandleFunc("DELETE "+appDeployPrefix+"uploads/{id}", s.imageUpload)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, appDeployPrefix) {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if s.config.AppDeployTokens == nil || s.config.Apps == nil {
			writeJSON(w, 503, map[string]string{"error": "Docker 自动部署尚未启用"})
			return
		}
		grant, ok := s.authenticateDeployment(w, r, s.config.AppDeployTokens)
		if !ok {
			return
		}
		if grant.AppID == "" || grant.ProjectID != "" {
			s.deploymentUnauthorized(w)
			return
		}
		if strings.HasPrefix(r.URL.Path, appDeployPrefix+"uploads") && !grant.AllowsImage(true) {
			writeJSON(w, 403, map[string]string{"error": registryTokenGuidance})
			return
		}
		ctx := context.WithValue(r.Context(), deployContextKey{}, grant)
		ctx = context.WithValue(ctx, authContextKey{}, grant.User)
		mux.ServeHTTP(w, r.WithContext(ctx))
	})
}

// automationAppResponse 返回有界任务摘要，不包含环境变量、凭据或完整容器配置。
func (s *Server) automationAppResponse(r *http.Request, app containerapp.App) map[string]any {
	grant, _ := deploymentGrant(r)
	value := map[string]any{"appId": app.ID, "slug": app.Slug, "name": app.Name, "image": app.Image, "generation": app.Generation, "status": app.Status, "url": s.appURL(r, app.Slug), "error": app.Error, "canceled": app.Canceled}
	value["canConfigure"] = grant.CanConfigure
	value["canUploadImage"] = app.AllowsDeployment(grant.Token, true)
	value["canDeployImage"] = app.AllowsDeployment(grant.Token, false)
	if len(app.ExtraDataPaths) > 0 {
		value["extraDataPaths"] = app.ExtraDataPaths
	}
	value["port"], value["healthPath"], value["dataPath"] = app.Port, app.HealthPath, app.DataPath
	if app.Status == "pending" {
		value["stage"] = "queued"
	}
	if app.Status == "deploying" {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if progress, err := s.config.Apps.Runtime().Progress(ctx, app.ID, app.Generation); err == nil && progress.Generation == app.Generation {
			value["stage"] = progress.Stage
		}
	}
	return value
}

// automationAppStatus 的可选代次必须一致，防止把后来的部署误认为本次成功。
func (s *Server) automationAppStatus(w http.ResponseWriter, r *http.Request) {
	grant, _ := deploymentGrant(r)
	app, err := s.config.Apps.Get(r.Context(), grant.AppID, containerapp.Actor{ID: grant.OwnerID})
	if err != nil {
		s.writeAppError(w, r, err)
		return
	}
	if values, exists := r.URL.Query()["generation"]; exists {
		generation, parseErr := strconv.ParseInt(r.URL.Query().Get("generation"), 10, 64)
		if len(values) != 1 || parseErr != nil || generation < 1 {
			writeJSON(w, 400, map[string]string{"error": "任务代次无效"})
			return
		}
		if generation != app.Generation {
			s.writeAppError(w, r, containerapp.ErrConflict)
			return
		}
	}
	writeJSON(w, 200, s.automationAppResponse(r, app))
}

type appDeploymentRequest struct {
	containerapp.ImageUpdate
	ImageUploadID string `json:"imageUploadId"`
}

// UnmarshalJSON 严格拒绝重复键、大小写别名和未知字段，避免误用两份配置或基线。
func (d *appDeploymentRequest) UnmarshalJSON(raw []byte) error {
	type wire appDeploymentRequest
	return jsonv2.Unmarshal(raw, (*wire)(d), jsonv2.RejectUnknownMembers(true))
}

// automationAppDeploy 只提交持久化任务，请求断开不会中止已经接受的部署。
func (s *Server) automationAppDeploy(w http.ResponseWriter, r *http.Request) {
	var input appDeploymentRequest
	if !readAppJSON(w, r, &input) {
		return
	}
	grant, _ := deploymentGrant(r)
	var app containerapp.App
	var err error
	if !containerapp.ValidID(input.RequestID) || input.ExpectedGeneration < 1 {
		writeJSON(w, 400, map[string]string{"error": "请提供规范 requestId 和明确的 expectedGeneration"})
		return
	}
	if input.ConfigPatch != nil && !grant.CanConfigure {
		s.writeAppError(w, r, containerapp.ErrConfigureDenied)
		return
	}
	if input.ImageUploadID != "" {
		if input.Image != "" || input.RequestID != input.ImageUploadID {
			writeJSON(w, 400, map[string]string{"error": "镜像包部署不能同时指定镜像地址，且 requestId 必须与 imageUploadId 一致"})
			return
		}
		if !grant.AllowsImage(true) {
			writeJSON(w, 403, map[string]string{"error": registryTokenGuidance})
			return
		}
		app, err = s.deployImageUpload(r, grant, input.ImageUpdate)
		if s.writeImageUploadError(w, r, err) {
			return
		}
	} else {
		if strings.TrimSpace(input.Image) == "" {
			writeJSON(w, 400, map[string]string{"error": "请提供镜像地址或已完成的镜像包上传编号"})
			return
		}
		if !grant.AllowsImage(false) {
			writeJSON(w, 403, map[string]string{"error": "此 Token 仅允许用 --file 上传镜像包。要用 --image，请签发允许仓库镜像的 Token"})
			return
		}
		app, err = s.config.Apps.DeployImage(r.Context(), grant, input.ImageUpdate)
	}
	if errors.Is(err, deploytoken.ErrInvalid) {
		s.deploymentUnauthorized(w)
		return
	}
	if err != nil {
		s.writeAppError(w, r, err)
		return
	}
	writeJSON(w, 202, s.automationAppResponse(r, app))
}
