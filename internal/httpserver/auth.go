package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/google/uuid"
	"stacknest/server/internal/activity"
	"stacknest/server/internal/auth"
	"stacknest/server/internal/generated"
)

const sessionCookie = "stacknest_session"

// sessionCookieName 在 HTTPS 使用浏览器强制主机隔离的名称，本地 HTTP 保留开发会话。
func sessionCookieName(r *http.Request) string {
	if requestScheme(r) == "https" {
		return "__Host-" + sessionCookie
	}
	return sessionCookie
}

type authContextKey struct{}

type loginCounter struct {
	count int
	reset time.Time
}

const maxLoginCounters = 2048

type loginLimiter struct {
	mu       sync.Mutex
	counters map[string]loginCounter
	order    []string
	now      func() time.Time
}

// newLoginLimiter 创建按客户端 IP 计数的短时登录限流器。
func newLoginLimiter() *loginLimiter {
	return &loginLimiter{counters: make(map[string]loginCounter), now: time.Now}
}

// allow 在一分钟内限制同一客户端对登录端点的请求数量。
func (l *loginLimiter) allow(key string, max int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	// 窗口从首次请求开始固定一分钟，按创建顺序移除已到期的记录。
	for len(l.order) > 0 {
		oldest := l.order[0]
		if now.Before(l.counters[oldest].reset) {
			break
		}
		delete(l.counters, oldest)
		l.order[0] = ""
		l.order = l.order[1:]
	}
	counter, exists := l.counters[key]
	if !exists {
		if len(l.counters) >= maxLoginCounters {
			return false
		}
		counter = loginCounter{reset: now.Add(time.Minute)}
		l.order = append(l.order, key)
	}
	if counter.count >= max {
		return false
	}
	counter.count++
	l.counters[key] = counter
	return true
}

// protect 对项目及邮箱管理接口验证服务端会话和管理员权限。
func (s *Server) protect(next http.Handler) http.Handler {
	if s.auth == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if strings.HasPrefix(path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		if strings.HasPrefix(path, "/api/") && r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			if !sameOrigin(r) {
				writeJSON(w, http.StatusForbidden, generated.ErrorResponse{Error: "请求来源不受信任"})
				return
			}
		}
		if strings.HasPrefix(path, "/api/") && path != "/api/health" && !strings.HasPrefix(path, "/api/auth/") {
			user, err := s.currentUser(r)
			if err != nil {
				if !errors.Is(err, auth.ErrNotFound) {
					slog.ErrorContext(r.Context(), "load auth session", "error", err)
					writeJSON(w, http.StatusInternalServerError, generated.ErrorResponse{Error: "暂时无法验证登录状态"})
					return
				}
				writeJSON(w, http.StatusUnauthorized, generated.ErrorResponse{Error: "请先登录"})
				return
			}
			if (path == "/api/apps/limits" || path == "/api/users/app-limits" || strings.HasPrefix(path, "/api/users/") && strings.HasSuffix(path, "/app-limits")) && user.Role != auth.RoleSuperAdmin {
				writeJSON(w, 403, generated.ErrorResponse{Error: "仅超级管理员可配置应用资源"})
				return
			}
			if path == "/api/network" && user.Role != auth.RoleSuperAdmin {
				writeJSON(w, http.StatusForbidden, generated.ErrorResponse{Error: "仅超级管理员可配置容器网络"})
				return
			}
			if (strings.HasPrefix(path, "/api/users") || path == "/api/system" || strings.HasPrefix(path, "/api/backups")) && !auth.IsAdmin(user.Role) {
				writeJSON(w, http.StatusForbidden, generated.ErrorResponse{Error: "仅管理员可访问"})
				return
			}
			r = r.WithContext(context.WithValue(r.Context(), authContextKey{}, user))
		}
		next.ServeHTTP(w, r)
	})
}

// sameOrigin 校验写请求的 Origin 或 Referer，防止跨站使用会话 Cookie。
func sameOrigin(r *http.Request) bool {
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return false
	}
	source := r.Header.Get("Origin")
	if source == "" {
		source = r.Header.Get("Referer")
	}
	if source == "" {
		return false
	}
	parsed, err := url.Parse(source)
	return err == nil && strings.EqualFold(parsed.Scheme, requestScheme(r)) && strings.EqualFold(parsed.Host, r.Host) && parsed.User == nil
}

// currentUser 从 HttpOnly Cookie 加载当前会话。
func (s *Server) currentUser(r *http.Request) (auth.User, error) {
	cookie, err := r.Cookie(sessionCookieName(r))
	if err != nil {
		return auth.User{}, auth.ErrNotFound
	}
	return s.auth.CurrentUser(r.Context(), cookie.Value)
}

// setSessionCookie 写入仅主机可用的严格同站会话 Cookie。
func setSessionCookie(w http.ResponseWriter, r *http.Request, token string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName(r), Value: token, Path: "/", HttpOnly: true,
		Secure: requestScheme(r) == "https", SameSite: http.SameSiteStrictMode,
		MaxAge: maxAge,
	})
}

// readAuthJSON 严格读取小体积 JSON 登录请求。
func readAuthJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		writeJSON(w, http.StatusUnsupportedMediaType, generated.ErrorResponse{Error: "请发送 JSON 请求"})
		return false
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeJSON(w, http.StatusBadRequest, generated.ErrorResponse{Error: "请求内容无效"})
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, generated.ErrorResponse{Error: "请求内容无效"})
		return false
	}
	return true
}

// authUserResponse 将业务用户转换为 OpenAPI 响应类型。
func authUserResponse(user auth.User) generated.AuthUser {
	return generated.AuthUser{Id: user.ID, Email: openapi_types.Email(user.Email), Role: generated.AuthUserRole(user.Role), CreatedAt: user.CreatedAt}
}

// requestIP 返回反向代理记录的客户端 IP；直连时使用远端地址。
func requestIP(r *http.Request) string {
	if value := net.ParseIP(r.Header.Get("X-Real-IP")); value != nil {
		return value.String()
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

// RequestLoginCode 请求邮件验证码，不暴露邮箱是否在白名单中。
func (s *Server) RequestLoginCode(w http.ResponseWriter, r *http.Request) {
	if !s.limiter.allow("request:"+requestIP(r), 10) {
		w.Header().Set("Retry-After", "60")
		writeJSON(w, http.StatusTooManyRequests, generated.ErrorResponse{Error: "请求过于频繁，请稍后重试"})
		return
	}
	var input struct {
		Email string `json:"email"`
	}
	if !readAuthJSON(w, r, &input) {
		return
	}
	if _, err := auth.NormalizeEmail(input.Email); err != nil {
		writeJSON(w, http.StatusBadRequest, generated.ErrorResponse{Error: "邮箱格式无效"})
		return
	}
	if err := s.auth.RequestCode(r.Context(), input.Email); err != nil {
		slog.ErrorContext(r.Context(), "send login code failed", "error", err)
	}
	w.WriteHeader(http.StatusAccepted)
}

// VerifyLoginCode 校验一次性验证码并建立会话。
func (s *Server) VerifyLoginCode(w http.ResponseWriter, r *http.Request) {
	if !s.limiter.allow("verify:"+requestIP(r), 15) {
		w.Header().Set("Retry-After", "60")
		writeJSON(w, http.StatusTooManyRequests, generated.ErrorResponse{Error: "请求过于频繁，请稍后重试"})
		return
	}
	var input struct {
		Email string `json:"email"`
		Code  string `json:"code"`
	}
	if !readAuthJSON(w, r, &input) {
		return
	}
	user, token, err := s.auth.VerifyCode(r.Context(), input.Email, input.Code)
	if errors.Is(err, auth.ErrInvalidCode) {
		var rejected *auth.RejectedLogin
		if errors.As(err, &rejected) {
			s.recordLogin(r, rejected.Account, "login", "failed", "验证码无效或已过期，未建立会话")
		}
		writeJSON(w, http.StatusBadRequest, generated.ErrorResponse{Error: "验证码无效或已过期"})
		return
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "verify login code failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, generated.ErrorResponse{Error: "登录失败"})
		return
	}
	setSessionCookie(w, r, token, int(auth.SessionTTL.Seconds()))
	s.recordLogin(r, user, "login", "succeeded", "已通过邮箱验证码登录")
	writeJSON(w, http.StatusOK, authUserResponse(user))
}

// recordLogin 只记录真实账号的验证结果和主动退出，不保存验证码、IP 或会话标识。
func (s *Server) recordLogin(r *http.Request, user auth.User, action, status, message string) {
	if s.config.Activity == nil || user.ID == "" {
		return
	}
	event := activity.Event{ID: requestID(r), CreatedAt: time.Now().UTC(), ActorID: user.ID, Actor: user.Email, Action: action, Status: status, Message: message}
	if err := s.config.Activity.Append(event); err != nil {
		slog.ErrorContext(r.Context(), "record login activity", "request_id", event.ID, "error", err)
	}
}

// GetAuthSession 返回当前登录用户。
func (s *Server) GetAuthSession(w http.ResponseWriter, r *http.Request) {
	user, err := s.currentUser(r)
	if err != nil {
		if !errors.Is(err, auth.ErrNotFound) {
			slog.ErrorContext(r.Context(), "get auth session", "error", err)
			writeJSON(w, http.StatusInternalServerError, generated.ErrorResponse{Error: "暂时无法验证登录状态"})
			return
		}
		writeJSON(w, http.StatusUnauthorized, generated.ErrorResponse{Error: "请先登录"})
		return
	}
	writeJSON(w, http.StatusOK, authUserResponse(user))
}

// Logout 撤销会话并删除浏览器 Cookie。
func (s *Server) Logout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookieName(r)); err == nil {
		user, err := s.auth.Logout(r.Context(), cookie.Value)
		if err != nil {
			slog.ErrorContext(r.Context(), "logout failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, generated.ErrorResponse{Error: "退出登录失败"})
			return
		}
		s.recordLogin(r, user, "logout", "succeeded", "已主动退出本次会话")
	}
	setSessionCookie(w, r, "", -1)
	w.WriteHeader(http.StatusNoContent)
}

// ListUsers 返回邮箱白名单。
func (s *Server) ListUsers(w http.ResponseWriter, r *http.Request) {
	users, err := s.auth.ListUsers(r.Context())
	if err != nil {
		slog.ErrorContext(r.Context(), "list users", "error", err)
		writeJSON(w, http.StatusInternalServerError, generated.ErrorResponse{Error: "用户列表加载失败"})
		return
	}
	actor := s.requestUser(r)
	response := generated.UserListResponse{Users: make([]generated.AuthUser, 0, len(users)), CanManageSuperAdmins: s.auth.CanManageSuperAdmins(actor)}
	var lastLogins map[string]time.Time
	if s.config.Activity != nil {
		lastLogins, err = s.config.Activity.LastLogins(r.Context())
		if err != nil {
			slog.WarnContext(r.Context(), "read recent logins", "error", err)
		}
	}
	if loginURL, err := auth.NormalizeInvitationURL(s.config.InvitationLoginURL); err == nil {
		response.InvitationLoginUrl = &loginURL
	}
	for _, user := range users {
		item := authUserResponse(user)
		protected := s.auth.RoleProtected(user)
		item.RoleProtected = &protected
		if actor.Role == auth.RoleSuperAdmin || actor.ID == user.ID {
			item.ActiveSessions, item.LastLoginAt = &user.ActiveSessions, user.LastLoginAt
			if last, ok := lastLogins[user.ID]; ok && (item.LastLoginAt == nil || last.After(*item.LastLoginAt)) {
				item.LastLoginAt = &last
			}
		}
		response.Users = append(response.Users, item)
	}
	writeJSON(w, http.StatusOK, response)
}

// AddUser 允许管理员添加普通用户，超管额外可添加管理员，邀请仍需主动勾选。
func (s *Server) AddUser(w http.ResponseWriter, r *http.Request) {
	var input generated.AddUserRequest
	if !readAuthJSON(w, r, &input) {
		return
	}
	role := auth.RoleUser
	if input.Role != nil {
		role = string(*input.Role)
	}
	if role != auth.RoleUser && role != auth.RoleAdmin {
		writeJSON(w, 400, generated.ErrorResponse{Error: "只能添加普通用户或管理员"})
		return
	}
	if role == auth.RoleAdmin && s.requestUser(r).Role != auth.RoleSuperAdmin {
		writeJSON(w, 403, generated.ErrorResponse{Error: "仅超级管理员可添加管理员"})
		return
	}
	sendInvitation := input.SendInvitation != nil && *input.SendInvitation
	if sendInvitation {
		if _, err := auth.NormalizeInvitationURL(s.config.InvitationLoginURL); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, generated.ErrorResponse{Error: "邀请登录地址尚未配置，请取消勾选发送邀请后添加"})
			return
		}
	}
	var user auth.User
	var err error
	if role == auth.RoleAdmin {
		user, err = s.auth.AddAdministrator(r.Context(), s.requestUser(r), string(input.Email))
	} else {
		user, err = s.auth.AddUser(r.Context(), string(input.Email))
	}
	switch {
	case errors.Is(err, auth.ErrForbidden):
		writeJSON(w, 403, generated.ErrorResponse{Error: "仅超级管理员可添加管理员"})
	case errors.Is(err, auth.ErrInvalidEmail):
		writeJSON(w, http.StatusBadRequest, generated.ErrorResponse{Error: "邮箱格式无效"})
	case errors.Is(err, auth.ErrExists):
		writeJSON(w, http.StatusConflict, generated.ErrorResponse{Error: "邮箱已在登录名单中"})
	case err != nil:
		slog.ErrorContext(r.Context(), "add user", "error", err)
		writeJSON(w, http.StatusInternalServerError, generated.ErrorResponse{Error: "添加邮箱失败"})
	default:
		if s.config.Activity != nil {
			actor := s.requestUser(r)
			if logErr := s.config.Activity.Append(activity.Event{ID: uuid.NewString(), CreatedAt: time.Now().UTC(), Action: "user-add", Actor: actor.Email, ActorID: actor.ID, Status: "succeeded", Message: "已添加登录邮箱：" + user.Email + "，角色：" + user.Role}); logErr != nil {
				slog.Error("record added user", "error", logErr)
			}
		}
		invitation := generated.InvitationStatusNotRequested
		if sendInvitation {
			invitation = generated.InvitationStatusSent
			if err := s.auth.SendInvitation(r.Context(), user.Email, s.config.InvitationLoginURL); err != nil {
				invitation = generated.InvitationStatusFailed
				slog.ErrorContext(r.Context(), "send user invitation failed", "user_id", user.ID, "request_id", requestID(r), "error", err)
			}
		}
		writeJSON(w, http.StatusCreated, generated.AddUserResponse{
			Id: user.ID, Email: openapi_types.Email(user.Email), Role: generated.AddUserResponseRole(user.Role),
			CreatedAt: user.CreatedAt, Invitation: invitation,
		})
	}
}

// DeleteUser 删除普通用户邮箱并撤销其会话。
func (s *Server) DeleteUser(w http.ResponseWriter, r *http.Request, id string) {
	email, err := s.auth.DeleteUser(r.Context(), id)
	switch {
	case errors.Is(err, auth.ErrNotFound):
		writeJSON(w, http.StatusNotFound, generated.ErrorResponse{Error: "用户不存在"})
	case errors.Is(err, auth.ErrCannotDelete):
		writeJSON(w, http.StatusForbidden, generated.ErrorResponse{Error: "不能删除管理员邮箱"})
	case err != nil:
		slog.ErrorContext(r.Context(), "delete user", "error", err)
		writeJSON(w, http.StatusInternalServerError, generated.ErrorResponse{Error: "删除邮箱失败"})
	default:
		event := newActivity(r, "user-delete")
		event.Status, event.Message = "succeeded", "已删除登录邮箱 "+email
		s.finishActivity(r, event)
		w.WriteHeader(http.StatusNoContent)
	}
}
