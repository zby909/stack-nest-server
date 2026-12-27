package httpserver

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"stacknest/server/internal/containerapp"
	"stacknest/server/internal/deploytoken"
	"stacknest/server/internal/resumable"
)

// createImageUpload 将镜像包绑定到当前会话用户及目标应用，分片阶段不保存环境变量和密码。
func (s *Server) createImageUpload(w http.ResponseWriter, r *http.Request) {
	if !s.appsReady(w) {
		return
	}
	var input struct {
		ID                 string `json:"id"`
		Slug               string `json:"slug"`
		AppID              string `json:"appId"`
		FileName           string `json:"fileName"`
		Size               int64  `json:"size"`
		SHA256             string `json:"sha256"`
		ExpectedGeneration int64  `json:"expectedGeneration"`
	}
	if !readAppJSON(w, r, &input) {
		return
	}
	actor := s.appActor(r)
	grant, automatic := deploymentGrant(r)
	if automatic {
		if !grant.AllowsImage(true) || input.AppID != "" || input.Slug != "" || input.ExpectedGeneration < 1 {
			s.writeUploadError(w, r, resumable.ErrInvalid)
			return
		}
		input.AppID, input.Slug = grant.AppID, grant.Slug
		actor = containerapp.Actor{ID: grant.OwnerID}
	} else if input.ExpectedGeneration != 0 {
		s.writeUploadError(w, r, resumable.ErrInvalid)
		return
	}
	if !containerapp.ValidSlug(input.Slug) || actor.ID == "" {
		s.writeUploadError(w, r, resumable.ErrInvalid)
		return
	}
	if input.AppID != "" {
		app, err := s.config.Apps.Get(r.Context(), input.AppID, actor)
		if err != nil || app.Slug != input.Slug {
			s.writeAppError(w, r, containerapp.ErrNotFound)
			return
		}
		if automatic && !app.AllowsDeployment(grant.Token, true) {
			writeJSON(w, 403, map[string]string{"error": "应用来源已变更，请签发允许上传镜像包的 Token"})
			return
		}
		if automatic && app.Generation != input.ExpectedGeneration {
			// 回执可在响应丢失后重读，新上传不能跟随新代次。
			old, e := s.imageUploads.Get(input.ID, s.uploadOwner(r))
			if e != nil || old.ResultID == "" || app.Generation != input.ExpectedGeneration+1 || !app.AcceptsArchive() {
				s.writeAppError(w, r, containerapp.ErrConflict)
				return
			}
		}
	}
	ticket, err := s.imageUploads.Create(s.uploadOwner(r), resumable.Request{ID: input.ID, Kind: "image", Slug: input.Slug, ProjectID: input.AppID, FileName: input.FileName, Size: input.Size, SHA256: input.SHA256, ImageGeneration: input.ExpectedGeneration})
	if err != nil {
		if errors.Is(err, resumable.ErrInvalid) {
			writeJSON(w, 400, map[string]string{"error": "请使用 docker save 导出的单个 .tar 镜像包，最大 2 GiB，并检查文件名和 SHA-256"})
			return
		}
		s.writeUploadError(w, r, err)
		return
	}
	writeUploadStatus(w, 201, ticket)
}

// imageUpload 只允许创建者读写自己的传输，不能凭上传编号选择其他人的镜像。
func (s *Server) imageUpload(w http.ResponseWriter, r *http.Request) {
	if !s.appsReady(w) {
		return
	}
	id, owner := r.PathValue("id"), s.uploadOwner(r)
	if owner == "" {
		s.writeUploadError(w, r, resumable.ErrNotFound)
		return
	}
	switch r.Method {
	case http.MethodGet:
		t, err := s.imageUploads.Get(id, owner)
		if err != nil {
			s.writeUploadError(w, r, err)
			return
		}
		writeUploadStatus(w, 200, t)
	case http.MethodPatch:
		offset, err := strconv.ParseInt(r.Header.Get("Upload-Offset"), 10, 64)
		if err != nil || offset < 0 || len(r.Header.Values("Upload-Offset")) != 1 {
			s.writeUploadError(w, r, resumable.ErrInvalid)
			return
		}
		s.appendChunk(w, r, s.imageUploads, id, owner, offset)
	case http.MethodDelete:
		if err := s.imageUploads.Delete(id, owner); err != nil && !errors.Is(err, resumable.ErrNotFound) {
			s.writeUploadError(w, r, err)
			return
		}
		w.WriteHeader(204)
	}
}

// saveImageUpload 将网页回执绑定到原应用和确切代次，避免旧请求认领后续部署。
func (s *Server) saveImageUpload(r *http.Request, id, uploadID string, input containerapp.Input, generation int64) (containerapp.App, error) {
	actor := s.appActor(r)
	if actor.ID == "" || input.Image != "" || input.Registry != nil || input.Empty {
		return containerapp.App{}, resumable.ErrInvalid
	}
	ticket, err := s.imageUploads.ForCompletion(r.Context(), uploadID, actor.ID)
	if err != nil {
		return containerapp.App{}, err
	}
	if ticket.Request.ProjectID != id || ticket.Request.Slug != strings.TrimSpace(input.Slug) {
		return containerapp.App{}, resumable.ErrConflict
	}
	if (id == "" && generation != 0) || (id != "" && generation < 1) {
		return containerapp.App{}, resumable.ErrInvalid
	}
	// 完成请求已经提交。即使浏览器断线，也要在有界时间内写完部署回执。
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Minute)
	defer cancel()
	want := strconv.FormatInt(generation+1, 10)
	if ticket.ResultID == "" {
		ticket, err = s.imageUploads.Publish(ctx, uploadID, actor.ID, func(t resumable.Ticket, reader io.Reader) (string, error) {
			if t.Request != ticket.Request {
				return "", resumable.ErrConflict
			}
			file, ok := reader.(*os.File)
			if !ok {
				return "", resumable.ErrInvalid
			}
			app, err := s.config.Apps.SaveArchive(ctx, id, actor, input, generation, t.Request.FileName, file)
			return app.ID + ":" + want, err
		})
		if err != nil {
			return containerapp.App{}, err
		}
	}
	resultID, committed, bound := strings.Cut(ticket.ResultID, ":")
	// 旧版回执只保存应用 ID。仅首次创建可确定为第一代。
	if !bound && id == "" {
		committed = "1"
	}
	if ticket.Request.ProjectID != id || ticket.Request.Slug != strings.TrimSpace(input.Slug) || !containerapp.ValidID(resultID) || (id != "" && resultID != id) {
		return containerapp.App{}, resumable.ErrConflict
	}
	if committed != want {
		return containerapp.App{}, containerapp.ErrConflict
	}
	app, err := s.config.Apps.Get(ctx, resultID, actor)
	if err == nil && app.Generation != generation+1 {
		return containerapp.App{}, containerapp.ErrConflict
	}
	return app, err
}

// writeImageUploadError 仅处理传输错误，部署限制和版本冲突由应用接口解释。
func (s *Server) writeImageUploadError(w http.ResponseWriter, r *http.Request, err error) bool {
	switch {
	case errors.Is(err, resumable.ErrChecksum):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "镜像包校验失败，已清理损坏的临时包。请检查原文件后重新上传"})
	case errors.Is(err, resumable.ErrNotFound), errors.Is(err, resumable.ErrConflict), errors.Is(err, resumable.ErrPublishing), errors.Is(err, resumable.ErrInvalid):
		s.writeUploadError(w, r, err)
	default:
		return false
	}
	return true
}

// deployImageUpload 绑定 Token、应用和原始代次。完成后仅返回同一任务，绝不跟随其他部署。
func (s *Server) deployImageUpload(r *http.Request, g deploytoken.Grant, input containerapp.ImageUpdate) (containerapp.App, error) {
	ctx, owner := r.Context(), s.uploadOwner(r)
	// match 也在锁内取得的发布快照上复查，防止会话被替换。
	match := func(t resumable.Ticket) bool {
		return t.Request.ProjectID == g.AppID && t.Request.Slug == g.Slug && t.Request.ImageGeneration == input.ExpectedGeneration
	}
	ticket, err := s.imageUploads.ForCompletion(ctx, input.RequestID, owner)
	if err != nil {
		return containerapp.App{}, err
	}
	if !match(ticket) {
		return containerapp.App{}, resumable.ErrConflict
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()
	if ticket.ResultID == "" {
		ticket, err = s.imageUploads.Publish(ctx, input.RequestID, owner, func(t resumable.Ticket, body io.Reader) (string, error) {
			file, ok := body.(*os.File)
			if !ok || !match(t) || t.Request != ticket.Request {
				return "", resumable.ErrConflict
			}
			app, err := s.config.Apps.DeployArchive(ctx, g, input, t.Request.FileName, file)
			return strconv.FormatInt(app.Generation, 10), err
		})
		if err != nil {
			return containerapp.App{}, err
		}
	}
	if !match(ticket) || ticket.ResultID != strconv.FormatInt(input.ExpectedGeneration+1, 10) {
		return containerapp.App{}, containerapp.ErrConflict
	}
	app, err := s.config.Apps.Get(ctx, g.AppID, containerapp.Actor{ID: g.OwnerID})
	if err == nil && app.Generation != input.ExpectedGeneration+1 {
		err = containerapp.ErrConflict
	}
	return app, err
}
