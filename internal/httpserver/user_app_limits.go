package httpserver

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"stacknest/server/internal/activity"
	"stacknest/server/internal/containerapp"
)

// superAdminEmail 返回当前认证服务配置的部署指定超管邮箱，便于事务内复核超管身份。
func (s *Server) superAdminEmail() string {
	if s.auth == nil {
		return ""
	}
	return s.auth.SuperAdminEmail()
}

// ListUserAppLimits 仅向超管返回全部账号的 Docker 应用预算与当前预留，不依赖运行器在线。
func (s *Server) ListUserAppLimits(w http.ResponseWriter, r *http.Request) {
	if !s.appLimitsUser(w, r) {
		return
	}
	list, err := s.config.Apps.ListUserLimits(r.Context(), s.superAdminEmail())
	if err != nil {
		s.writeUserAppLimitsError(w, r, err)
		return
	}
	writeJSON(w, 200, list)
}

// GetUserAppLimits 仅向超管返回单个用户的 Docker 应用预算和预留汇总。
func (s *Server) GetUserAppLimits(w http.ResponseWriter, r *http.Request) {
	if !s.appLimitsUser(w, r) {
		return
	}
	view, err := s.config.Apps.UserLimits(r.Context(), r.PathValue("id"), s.superAdminEmail())
	if err != nil {
		s.writeUserAppLimitsError(w, r, err)
		return
	}
	writeJSON(w, 200, view)
}

// UpdateUserAppLimits 校验同源、超管权限和乐观版本后，保存自定义用户预算或恢复默认预算。
func (s *Server) UpdateUserAppLimits(w http.ResponseWriter, r *http.Request) {
	if !s.appLimitsUser(w, r) {
		return
	}
	var body struct {
		UseDefault       bool   `json:"useDefault"`
		MaxApps          *int   `json:"maxApps"`
		TotalMemoryMiB   *int   `json:"totalMemoryMiB"`
		ExpectedRevision *int64 `json:"expectedRevision"`
	}
	if !readAuthJSON(w, r, &body) {
		return
	}
	if body.ExpectedRevision == nil || *body.ExpectedRevision < 0 {
		writeJSON(w, 400, map[string]string{"error": "请提供有效的配额版本"})
		return
	}
	if body.UseDefault {
		if body.MaxApps != nil || body.TotalMemoryMiB != nil {
			writeJSON(w, 400, map[string]string{"error": "恢复默认时不能同时指定自定义配额"})
			return
		}
	} else if body.MaxApps == nil || body.TotalMemoryMiB == nil {
		writeJSON(w, 400, map[string]string{"error": "请同时填写应用数量上限和内存总预算"})
		return
	}
	actor := s.requestUser(r)
	update := containerapp.UserLimitsUpdate{
		TargetUserID:     r.PathValue("id"),
		ActorID:          actor.ID,
		SuperAdminEmail:  s.superAdminEmail(),
		UseDefault:       body.UseDefault,
		ExpectedRevision: *body.ExpectedRevision,
	}
	if !body.UseDefault {
		update.Limits = containerapp.Limits{MaxApps: *body.MaxApps, TotalMemoryMiB: *body.TotalMemoryMiB}
	}
	view, err := s.config.Apps.UpdateUserLimits(r.Context(), update)
	if s.config.Activity != nil {
		status, message := "succeeded", ""
		if err != nil {
			status, message = "failed", "用户 Docker 应用配额更新失败"
		} else if body.UseDefault {
			message = fmt.Sprintf("已恢复用户 %s 的 Docker 应用配额为默认（%d 个应用，%d MiB）", view.Email, view.MaxApps, view.TotalMemoryMiB)
		} else {
			message = fmt.Sprintf("已更新用户 %s 的 Docker 应用配额：%d 个应用，%d MiB", view.Email, view.MaxApps, view.TotalMemoryMiB)
		}
		if logErr := s.config.Activity.Append(activity.Event{ID: uuid.NewString(), CreatedAt: time.Now().UTC(), Action: "app-limits", Actor: actor.Email, ActorID: actor.ID, Status: status, Message: message}); logErr != nil {
			slog.Error("record user app limits update", "error", logErr)
		}
	}
	if err != nil {
		s.writeUserAppLimitsError(w, r, err)
		return
	}
	writeJSON(w, 200, view)
}

// writeUserAppLimitsError 将用户配额领域错误映射为明确且不泄露内部信息的响应。
func (s *Server) writeUserAppLimitsError(w http.ResponseWriter, r *http.Request, err error) {
	status, message := 500, "用户 Docker 应用配额操作暂时失败"
	switch {
	case errors.Is(err, containerapp.ErrForbidden):
		status, message = 403, err.Error()
	case errors.Is(err, containerapp.ErrNotFound):
		status, message = 404, "用户不存在"
	case errors.Is(err, containerapp.ErrUserLimitsExempt), errors.Is(err, containerapp.ErrConflict), errors.Is(err, containerapp.ErrQuota):
		status, message = 409, err.Error()
	case errors.Is(err, containerapp.ErrInvalid):
		status, message = 400, strings.TrimPrefix(err.Error(), containerapp.ErrInvalid.Error()+": ")
	default:
		slog.ErrorContext(r.Context(), "user app limits request", "error", err)
	}
	writeJSON(w, status, map[string]string{"error": message})
}
