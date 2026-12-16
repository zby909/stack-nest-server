package httpserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"stacknest/server/internal/auth"
	"stacknest/server/internal/containerapp"
)

type domainFixture struct {
	imageAppStore
	rules []containerapp.Domain
}

// BindAppDomain 模拟写入规则。
func (f *domainFixture) BindAppDomain(_ context.Context, _ string, d containerapp.Domain) error {
	f.rules = append(f.rules, d)
	return nil
}

// AppDomains 列出测试规则。
func (f *domainFixture) AppDomains(context.Context, string) ([]containerapp.Domain, error) {
	return f.rules, nil
}

// UnbindAppDomain 删除测试规则。
func (f *domainFixture) UnbindAppDomain(_ context.Context, _, id string) (string, error) {
	for i, d := range f.rules {
		if d.ID == id {
			f.rules = slices.Delete(f.rules, i, i+1)
			return d.Pattern, nil
		}
	}
	return "", containerapp.ErrNotFound
}

// DomainRoute 模拟一次精确查找。
func (f *domainFixture) DomainRoute(_ context.Context, keys []string) (containerapp.Route, error) {
	for _, d := range f.rules {
		if slices.Contains(keys, d.Pattern) {
			return containerapp.Route{ID: f.app.ID, ContainerID: f.app.ContainerID}, nil
		}
	}
	return containerapp.Route{}, containerapp.ErrNotFound
}

// AppRoute 验证原有默认域名继续工作。
func (f *domainFixture) AppRoute(_ context.Context, slug string) (containerapp.Route, error) {
	if slug == f.app.Slug {
		return containerapp.Route{ID: f.app.ID, ContainerID: f.app.ContainerID}, nil
	}
	return containerapp.Route{}, containerapp.ErrNotFound
}

type domainRuntime struct{ containerapp.Runtime }

// Proxy 回显实际转发的 Host 和原始路径。
func (domainRuntime) Proxy(w http.ResponseWriter, r *http.Request, _, cid string) {
	io.WriteString(w, cid+" "+r.Host+r.URL.RequestURI())
}

// TestAppDomains 验证管理权限、动态地址、默认入口、原始请求及解除后的隔离。
func TestAppDomains(t *testing.T) {
	f := &domainFixture{}
	f.app = containerapp.App{ID: uuid.NewString(), OwnerID: "actor", Slug: "one", ContainerID: "running"}
	service := containerapp.New(f, domainRuntime{}, "secret", nil, nil)
	path := "/api/apps/" + f.app.ID + "/domains"
	// call 在真实鉴权路由切换角色、登录与请求来源。
	call := func(role, method, url, body, origin string, signed bool, want int) string {
		t.Helper()
		s := platformServer(t, role, nil)
		s.config.Apps = service
		s.config.AdminDomain = "control-room.example.org"
		s.config.BaseDomain = "example.org"
		req := platformRequest(method, url, origin, signed)
		req.Header.Set("Content-Type", "application/json")
		req.Body = io.NopCloser(strings.NewReader(body))
		w := httptest.NewRecorder()
		s.http.Handler.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s %s: %d %s", role, method, url, w.Code, w.Body)
		}
		return w.Body.String()
	}
	const owner = auth.RoleSuperAdmin
	const local = "http://localhost"
	call(owner, "POST", path, "{}", local, false, 401)
	call(owner, "POST", path, "{}", "https://other.example.org", true, 403)
	for _, role := range []string{auth.RoleAdmin, auth.RoleUser} {
		call(role, "POST", path, "{}", local, true, 403)
		call(role, "DELETE", path+"/"+uuid.NewString(), "", local, true, 403)
	}
	call(auth.RoleUser, "GET", "/api/apps/"+uuid.NewString()+"/domains", "", local, true, 404)
	for _, bad := range []string{"control-*", "demo", "stack-nest-aa", "*.example.org"} {
		call(owner, "POST", path, `{"pattern":"`+bad+`"}`, local, true, 400)
	}
	call(owner, "POST", path, `{"pattern":"ai"}`, local, true, 200)
	var d containerapp.Domain
	if json.Unmarshal([]byte(call(owner, "POST", path, `{"pattern":" AI-* "}`, local, true, 200)), &d) != nil || d.Pattern != "ai-*" {
		t.Fatal(d)
	}
	if v := call(auth.RoleUser, "GET", path, "", local, true, 200); !strings.Contains(v, `"canManage":false`) || !strings.Contains(v, "ai-*") {
		t.Fatal(v)
	}
	s := platformServer(t, owner, nil)
	s.config.Apps = service
	s.config.AdminDomain = "control-room.example.org"
	s.config.BaseDomain = "example.org"
	// visit 通过管理路径验证别名请求只到达应用。
	visit := func(host string, want int) {
		t.Helper()
		req := httptest.NewRequest("GET", "http://"+host+"/api/health?test=1", nil)
		w := httptest.NewRecorder()
		s.http.Handler.ServeHTTP(w, req)
		if w.Code != want || want == 200 && w.Body.String() != "running "+host+"/api/health?test=1" {
			t.Fatalf("%s %d %s", host, w.Code, w.Body)
		}
	}
	for _, host := range []string{"ai.example.org", "ai-user-1.example.org", "AI-Bob.example.org", "ai-1.localhost:8000", "stack-nest--app-one.example.org"} {
		visit(host, 200)
	}
	for _, host := range []string{"unknown.example.org", "ai-.example.org", "ai--a.example.org", "ai-user.sub.example.org", "ai.localhost.example.org", "aix.example.org"} {
		visit(host, 404)
	}
	f.app.ContainerID = ""
	visit("ai-2.example.org", 503)
	f.app.ContainerID = "running"
	call(owner, "DELETE", path+"/"+d.ID, "", local, true, 200)
	visit("ai-user-1.example.org", 404)
	visit("ai.example.org", 200)
}
