package deployclient

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"
)

const adminAppID = "49f04a2b-9c91-40ad-b3b3-f080cb133731"

// TestAdminURLPages 覆盖后台路由、合法项目名边界、端口和本机隧道。
func TestAdminURLPages(t *testing.T) {
	const origin = "https://Admin.example.test:8443"
	for _, path := range []string{
		"", "/", "/projects", "/apps", "/activity", "/users", "/system", "/network",
		"/projects/x", "/projects/" + strings.Repeat("a", 52), "/projects/demo-1/overview",
		"/projects/demo/versions", "/projects/demo/files", "/projects/demo/activity", "/projects/demo/settings",
		"/apps/" + adminAppID, "/apps/" + adminAppID + "/overview", "/apps/" + adminAppID + "/logs", "/apps/" + adminAppID + "/automation",
	} {
		c, err := New(origin+path, "fixture-token")
		if err != nil || c.BaseURL != origin || c.Token != "fixture-token" {
			t.Errorf("unexpected origin or token for %q: %v", path, err)
		}
	}
	for _, base := range []string{"https://example.test", "http://localhost:8080", "http://127.0.0.1:9090", "http://[::1]:8080"} {
		c, err := New("  "+base+"/projects  ", "fixture-token")
		if err != nil || c.BaseURL != base {
			t.Errorf("unexpected origin for %q: %v", base, err)
		}
	}
}

// TestAdminURLRejected 拒绝非后台路径、编码变体和敏感输入，提示不回显原地址。
func TestAdminURLRejected(t *testing.T) {
	const origin = "https://private.example.test"
	bad := []string{
		"", "private.example.test/projects", "//private.example.test/projects", "localhost:8080/projects",
		"ftp://private.example.test/projects", "http://private.example.test", "http://192.0.2.1/projects",
		"http://localhost.private.example.test/projects", "https://private:secret@example.test/projects", "https://@example.test/",
		"https://:443/projects", "https://private.example.test:65536/projects", "https://private.example.test:/projects",
		"https://private.example.test:bad/projects", "https://private.example.test\n/projects",
	}
	for _, path := range []string{
		"/a", "/admin/projects", "/projects/", "/projects//demo", "/projects/../projects", "//projects", `/projects\demo`,
		"/api", "/api/deploy/v1/project", "/sites/demo", "/assets/logo.png", "/projects/demo.png", "/login",
		"/projects/-demo", "/projects/demo-", "/projects/Demo", "/projects/x_y", "/projects/" + strings.Repeat("a", 53),
		"/projects/demo/logs", "/projects/demo/files/more", "/apps/demo", "/apps/" + strings.ToUpper(adminAppID),
		"/apps/" + adminAppID + "/settings", "/apps/" + adminAppID + "/logs/more",
		"?token=secret", "#secret", "?", "#", "/projects?", "/projects#", "/projects/demo?next=secret", "/projects/demo#secret",
		"/%70rojects", "/projects%2Fdemo", "/projects/d%65mo", "/projects/demo%2fsettings", "/projects%252Fdemo", "/%zz",
	} {
		bad = append(bad, origin+path)
	}
	for _, raw := range bad {
		_, err := New(raw, "fixture-token")
		if err == nil {
			t.Errorf("accepted invalid address %q", raw)
			continue
		}
		msg := err.Error()
		if !strings.Contains(msg, "根地址") || !strings.Contains(msg, "https://stack-nest.example.com") ||
			!strings.Contains(msg, "HTTPS") || strings.Contains(msg, "private") || strings.Contains(msg, "secret") {
			t.Errorf("unsafe or unclear address prompt for %q: %q", raw, msg)
		}
	}
}

type adminURLTransport func(*http.Request) (*http.Response, error)

// RoundTrip 用内存响应验证 CLI 的实际请求，不建立连接。
func (f adminURLTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestAdminURLCLI 验证环境变量和命令行参数只选来源，页面中的项目名不覆盖 Token 绑定。
func TestAdminURLCLI(t *testing.T) {
	const origin = "https://admin.example.test:9443"
	t.Setenv("STACKNEST_DEPLOY_TOKEN", "fixture-token")
	t.Setenv("STACKNEST_URL", origin+"/projects/other/settings")
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	calls := 0
	redirect := false
	http.DefaultTransport = adminURLTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != "GET" || r.URL.String() != origin+"/api/deploy/v1/project" || r.Header.Get("Authorization") != "Bearer fixture-token" {
			t.Fatal("request changed target or credentials")
		}
		if redirect {
			return &http.Response{StatusCode: 307, Header: http.Header{"Location": {"https://elsewhere.example.test/"}}, Body: http.NoBody}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":"prj-1","slug":"bound"}`))}, nil
	})
	var out, stderr bytes.Buffer
	if code := Main(t.Context(), []string{"status"}, &out, &stderr); code != 0 || calls != 1 || !strings.Contains(out.String(), `"bound"`) {
		t.Fatalf("unexpected status from STACKNEST_URL: %d, %s", code, stderr.String())
	}
	t.Setenv("STACKNEST_URL", "https://ignored.example.test")
	redirect = true
	if code := Main(t.Context(), []string{"status", "--url", origin + "/projects"}, io.Discard, &stderr); code != 1 || calls != 2 {
		t.Fatalf("expected --url to override the environment and stop on redirect: code=%d calls=%d", code, calls)
	}
}
