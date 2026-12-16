package httpserver

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"stacknest/server/internal/containerapp"
)

// readAppJSON 严格限制配置体积，拒绝未知字段和拼接 JSON。
func readAppJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		writeJSON(w, 415, map[string]string{"error": "请发送 JSON 请求"})
		return false
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, containerapp.ConfigJSONLimit))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeJSON(w, 400, map[string]string{"error": "应用配置格式无效或过大"})
		return false
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		writeJSON(w, 400, map[string]string{"error": "应用配置只能包含一份 JSON"})
		return false
	}
	return true
}

// appBoundary 在后台鉴权之前按专用主机名分流，程序不能调用管理端接口。
func (s *Server) appBoundary(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _ := splitHost(r.Host)
		host = strings.TrimSuffix(host, ".")
		label, base, found := strings.Cut(host, ".")
		public := strings.ToLower(s.config.BaseDomain)
		knownBase := found && (base == "localhost" || public != "" && base == public)
		canonical := strings.HasPrefix(label, containerapp.HostPrefix)
		if !canonical {
			admin := s.config.AdminDomain
			if admin == "" && public != "" {
				admin = "stack-nest." + public
			}
			if strings.EqualFold(host, admin) || isLoopbackHost(host) || s.isVersionHost(host) || previewSlug(host) != "" {
				next.ServeHTTP(w, r)
				return
			}
			if !knownBase && !strings.HasSuffix(host, ".localhost") && (public == "" || !strings.HasSuffix(host, "."+public)) {
				next.ServeHTTP(w, r)
				return
			}
		}
		if !knownBase || s.config.Apps == nil {
			http.NotFound(w, r)
			return
		}
		var value containerapp.Route
		var err error
		if canonical {
			value, err = s.config.Apps.Resolve(r.Context(), strings.TrimPrefix(label, containerapp.HostPrefix))
		} else {
			value, err = s.config.Apps.ResolveDomain(r.Context(), label, s.adminLabel())
		}
		if errors.Is(err, containerapp.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			slog.ErrorContext(r.Context(), "resolve app route", "request_id", requestID(r), "error", err)
			http.Error(w, "应用路由暂时不可用", http.StatusServiceUnavailable)
			return
		}
		if value.ContainerID == "" || value.Action == "delete" || value.Status == "stopped" {
			http.Error(w, "应用尚未运行", 503)
			return
		}
		s.config.Apps.Runtime().Proxy(w, r, value.ID, value.ContainerID)
	})
}
