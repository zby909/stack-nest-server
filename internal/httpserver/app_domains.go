package httpserver

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"stacknest/server/internal/activity"
	"stacknest/server/internal/auth"
	"stacknest/server/internal/containerapp"
)

// adminLabel 仅保留基础域名下的管理地址，外部管理域名不占用该命名空间。
func (s *Server) adminLabel() string {
	admin, base, ok := strings.Cut(strings.ToLower(s.config.AdminDomain), ".")
	if ok && (base == "localhost" || strings.EqualFold(base, s.config.BaseDomain)) {
		return admin
	}
	return ""
}

// appDomains 所有者和管理员可查看，只有超管可以分配或释放共享域名。
func (s *Server) appDomains(w http.ResponseWriter, r *http.Request) {
	writable := s.auth != nil && s.requestUser(r).Role == auth.RoleSuperAdmin
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	if !read && !writable {
		writeJSON(w, 403, map[string]string{"error": "仅超级管理员可分配应用域名"})
		return
	}
	if !s.appsReady(w) {
		return
	}
	apps := s.config.Apps
	actor := s.appActor(r)
	a, err := apps.DomainApp(r.Context(), r.PathValue("id"), actor)
	if err != nil {
		s.writeAppError(w, r, err)
		return
	}
	if read {
		domains, err := apps.Domains(r.Context(), a)
		if err != nil {
			s.writeAppError(w, r, err)
			return
		}
		writeJSON(w, 200, map[string]any{"domains": domains, "canManage": writable, "suffix": s.appDomainSuffix(r)})
		return
	}
	var d containerapp.Domain
	message := "绑定应用域名 "
	if r.Method == http.MethodPost {
		var input struct {
			Pattern string `json:"pattern"`
		}
		if !readAppJSON(w, r, &input) {
			return
		}
		d, err = apps.BindDomain(r.Context(), a, input.Pattern, s.adminLabel())
	} else {
		message = "解除应用域名 "
		d.ID = r.PathValue("bindingId")
		d.Pattern, err = apps.UnbindDomain(r.Context(), a, d.ID)
	}
	if errors.Is(err, containerapp.ErrDomainTaken) {
		writeJSON(w, 409, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		s.writeAppError(w, r, err)
		return
	}
	if s.config.Activity != nil {
		event := activity.Event{ID: uuid.NewString(), CreatedAt: time.Now().UTC(), Action: "app-domain", Slug: a.Slug,
			Actor: actor.Email, ActorID: actor.ID, ProjectOwnerID: a.OwnerID, Status: "succeeded", Message: message + d.Pattern}
		if err := s.config.Activity.Append(event); err != nil {
			slog.Error("record domain change", "error", err)
		}
	}
	s.refreshTraffic(r.Context())
	writeJSON(w, 200, d)
}
