package httpserver

import (
	"archive/zip"
	"bytes"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"stacknest/server/internal/auth"
)

// TestDeploySkillDownload 允许已登录的普通用户下载安装包，但不把部署 Token 当作后台会话。
func TestDeploySkillDownload(t *testing.T) {
	server := platformServer(t, auth.RoleUser, nil)
	for _, loggedIn := range []bool{false, true} {
		req := platformRequest("GET", "/api/deploy-tools/skill", "http://localhost", loggedIn)
		if !loggedIn {
			req.Header.Set("Authorization", "Bearer snd_not_a_management_session")
		}
		res := httptest.NewRecorder()
		server.http.Handler.ServeHTTP(res, req)
		if res.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("download or authentication response is cacheable")
		}
		if !loggedIn {
			if res.Code != 401 {
				t.Fatalf("download without management session: %d", res.Code)
			}
			continue
		}
		if res.Code != 200 || res.Header().Get("Content-Type") != "application/zip" ||
			res.Header().Get("Content-Disposition") != `attachment; filename="stacknest-deploy-skill.zip"` {
			t.Fatalf("invalid download response: %d %v", res.Code, res.Header())
		}
		if _, err := zip.NewReader(bytes.NewReader(res.Body.Bytes()), int64(res.Body.Len())); err != nil {
			t.Fatal(err)
		}
	}
}

// TestDeploySkillOrigin 从登录接口取真实 ZIP，验证各实例相互独立，域名仅来自部署配置。
func TestDeploySkillOrigin(t *testing.T) {
	user := platformServer(t, auth.RoleUser, nil).auth
	for _, tc := range []struct{ domain, want string }{
		{"Admin.Example.org", "https://admin.example.org"},
		{"cloud.example.net", "https://cloud.example.net"},
		{"", "未设置"},
		{"https://admin.example.org/login", "未设置"},
		{"admin.example.org@other.test", "未设置"},
		{"admin.example.org\nextra", "未设置"},
		{"admin.example.org?token=secret", "未设置"},
		{"admin.example.org/", "未设置"},
	} {
		server := New(Config{SitesDir: t.TempDir(), AdminDomain: tc.domain, InvitationLoginURL: "https://invite.example.org/login"}, nil, user)
		req := platformRequest("GET", "/api/deploy-tools/skill", "http://localhost", true)
		req.Header.Set("X-Forwarded-Host", "proxy.example.org")
		res := httptest.NewRecorder()
		server.http.Handler.ServeHTTP(res, req)
		if res.Code != 200 {
			t.Fatalf("%q: download returned %d", tc.domain, res.Code)
		}
		archive, err := zip.NewReader(bytes.NewReader(res.Body.Bytes()), int64(res.Body.Len()))
		if err != nil {
			t.Fatal(err)
		}
		file, err := archive.Open("stacknest-deploy/references/local-config.md")
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(file)
		file.Close()
		if err != nil {
			t.Fatal(err)
		}
		content := strings.ReplaceAll(string(data), "\r\n", "\n")
		if !strings.Contains(content, "默认管理端："+tc.want+"\n") || strings.Count(content, "https://") != strings.Count(tc.want, "https://") {
			t.Fatalf("%q: expected only %q in deployment config", tc.domain, tc.want)
		}
	}
}
