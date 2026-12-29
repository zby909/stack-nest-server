package httpserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"stacknest/server/internal/activity"
	"stacknest/server/internal/auth"
	"stacknest/server/internal/containerapp"
	"stacknest/server/internal/postgres"
	"stacknest/server/internal/storage"
)

type appTestRuntime struct{}

// Images 提供空清单供超管鉴权回归使用。
func (appTestRuntime) Images(context.Context, containerapp.ImageRequest) (containerapp.ImageInventory, error) {
	return containerapp.ImageInventory{Images: []containerapp.ImageUsage{}}, nil
}

// DeleteImage 只模拟镜像管理调用，不访问宿主。
func (appTestRuntime) DeleteImage(context.Context, containerapp.ImageRequest) error { return nil }

// Health 提供仅测试使用的可用状态。
func (appTestRuntime) Health(context.Context) error { return nil }

// Cancel 仅模拟控制接口，不访问 Docker 或宿主网络。
func (appTestRuntime) Cancel(context.Context, string, int64) error { return nil }

// Operate 不访问 Docker daemon。
func (appTestRuntime) Operate(context.Context, containerapp.Operation) (containerapp.Result, error) {
	return containerapp.Result{State: "running", ContainerID: "aaaaaaaaaaaa", ImageID: "test-image"}, nil
}

// State 不泄漏底层容器配置。
func (appTestRuntime) State(_ context.Context, _ string, cid string) (containerapp.Result, error) {
	return containerapp.Result{State: "running", ContainerID: cid, Health: "healthy", HealthCheck: "http", Usage: &containerapp.Usage{MemoryBytes: 1234, MemoryLimitBytes: 128 << 20, PIDs: 3}}, nil
}

// Logs 返回可用于遮盖检查的测试输出。
func (appTestRuntime) Logs(context.Context, string, string) (string, error) {
	return "secret-app-value", nil
}

// DeploymentLogs 返回测试启动错误，供鉴权和脱敏检查。
func (appTestRuntime) DeploymentLogs(context.Context, string, int64) (string, error) {
	return "startup failed: secret-app-value", nil
}

// Proxy 识别应用自己的 API 路径。
func (appTestRuntime) Proxy(w http.ResponseWriter, r *http.Request, _, _ string) {
	_, _ = w.Write([]byte("application:" + r.URL.Path))
}

// TestContainerAppsIntegration 验证真实数据库、会话、CSRF、所有权、配额与转交。
func TestContainerAppsIntegration(t *testing.T) {
	databaseURL := os.Getenv("STACKNEST_TEST_AUTH_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("temporary auth database required")
	}
	parsed, err := url.Parse(databaseURL)
	if err != nil || parsed.Path != "/stacknest_auth_test" {
		t.Fatal("dedicated test database required")
	}
	ctx := context.Background()
	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("TRUNCATE auth_users CASCADE"); err != nil {
		t.Fatal(err)
	}
	store, err := postgres.Open(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	secret := "test-only-secret-with-at-least-thirty-two-bytes"
	mailer := &testMailer{codes: map[string]string{}, sends: map[string]int{}}
	authentication, err := auth.NewService(store, mailer, secret)
	if err != nil {
		t.Fatal(err)
	}
	if err = authentication.BootstrapUsers(ctx, "admin@example.com", "owner@example.com"); err != nil {
		t.Fatal(err)
	}
	foreign, err := authentication.AddUser(ctx, "foreign@example.com")
	if err != nil {
		t.Fatal(err)
	}
	owner, _ := store.FindUserByEmail(ctx, "owner@example.com")
	admin, _ := store.FindUserByEmail(ctx, "admin@example.com")
	root := t.TempDir()
	events, err := activity.New(root)
	if err != nil {
		t.Fatal(err)
	}
	apps := containerapp.New(store, appTestRuntime{}, secret, storage.New(root), events)
	server := New(Config{Apps: apps, Activity: events, Addr: ":0", SitesDir: root, WebDir: root}, nil, authentication)
	// cookie 通过真实一次性验证码创建会话，不绕过认证。
	cookie := func(email string) *http.Cookie {
		if err := authentication.RequestCode(ctx, email); err != nil {
			t.Fatal(err)
		}
		_, token, err := authentication.VerifyCode(ctx, email, mailer.codes[email])
		if err != nil {
			t.Fatal(err)
		}
		return &http.Cookie{Name: sessionCookie, Value: token}
	}
	ownerCookie, foreignCookie, adminCookie := cookie(owner.Email), cookie(foreign.Email), cookie(admin.Email)
	// call 携带真实会话和同源请求头调用完整 HTTP 中间件。
	call := func(method, path, body string, cookie *http.Cookie, origin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Host = "localhost:8080"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		out := httptest.NewRecorder()
		server.http.Handler.ServeHTTP(out, req)
		return out
	}
	input := `{"name":"First app","slug":"first","image":"example/app:v1","port":3000,"memoryMiB":128,"cpus":0.5,"dataPath":"/app/data","healthPath":"/health","startupTimeoutSeconds":180,"env":{"SECRET":"secret-app-value"}}`
	for _, attempt := range []struct {
		cookie *http.Cookie
		origin string
		want   int
	}{{nil, "http://localhost:8080", 401}, {ownerCookie, "https://attacker.example", 403}} {
		if got := call("POST", "/api/apps", input, attempt.cookie, attempt.origin).Code; got != attempt.want {
			t.Fatalf("auth or csrf: %d", got)
		}
	}
	invalid := strings.TrimSuffix(input, "}") + `,"hostNetwork":true}`
	if got := call("POST", "/api/apps", invalid, ownerCookie, "http://localhost:8080").Code; got != 400 {
		t.Fatalf("unsafe parameter: %d", got)
	}
	created := call("POST", "/api/apps", input, ownerCookie, "http://localhost:8080")
	if created.Code != 202 {
		t.Fatalf("create: %d %s", created.Code, created.Body.String())
	}
	var response struct{ App containerapp.App }
	if json.Unmarshal(created.Body.Bytes(), &response) != nil || response.App.ID == "" {
		t.Fatal(created.Body.String())
	}
	id := response.App.ID
	if response.App.HealthPath != "/health" || response.App.StartupTimeoutSeconds != 180 {
		t.Fatal("health settings were not preserved")
	}
	usage := call("GET", "/api/apps/"+id, "", ownerCookie, "")
	if usage.Code != 200 || !strings.Contains(usage.Body.String(), `"memoryBytes":1234`) || !strings.Contains(usage.Body.String(), `"health":"healthy"`) {
		t.Fatal("authorized application usage missing", usage.Body.String())
	}
	var sealed string
	if err = db.QueryRow("SELECT sealed FROM container_apps WHERE id=$1", id).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sealed, "secret-app-value") || strings.Contains(created.Body.String(), "secret-app-value") {
		t.Fatal("secret leaked")
	}
	for _, path := range []string{"/api/apps/" + id, "/api/apps/" + id + "/logs", "/api/apps/" + id + "/deployment-logs", "/api/apps/" + id + "/traffic", "/api/apps/" + id + "/data-export"} {
		if got := call("GET", path, "", foreignCookie, "").Code; got != 404 {
			t.Fatalf("foreign access: %d", got)
		}
		if got := call("GET", path, "", adminCookie, "").Code; got != 200 {
			t.Fatalf("admin access: %d", got)
		}
	}
	if got := call("GET", "/api/apps/"+id+"/data-export?download=old", "", foreignCookie, "").Code; got != 404 {
		t.Fatalf("foreign download: %d", got)
	}
	if got := call("GET", "/api/apps/"+id+"/data-export?download=old", "", ownerCookie, "").Code; got != 409 {
		t.Fatalf("unavailable download: %d", got)
	}
	t.Run("authorized snapshot download", func(t *testing.T) {
		dir := t.TempDir()
		server.config.BackupStatusFile = filepath.Join(dir, "status.json")
		const stamp = "2026-11-20T03:00:00Z"
		const snap = "app-export-download"
		if err := os.Mkdir(filepath.Join(dir, snap), 0700); err != nil {
			t.Fatal(err)
		}
		files := map[string]string{
			"status.json":                     fmt.Sprintf(`{"version":1,"state":"succeeded","lastAttempt":{"stage":"completed","startedAt":%q,"finishedAt":%q},"lastSuccess":{"createdAt":%q,"databaseBytes":2,"filesBytes":4,"totalBytes":6},"retainedCount":1,"retainedBytes":6}`, stamp, stamp, stamp),
			"app-exports.json":                fmt.Sprintf(`{"directory":%q,"createdAt":%q,"apps":{%q:{"state":"ready","bytes":4}}}`, snap, stamp, id),
			filepath.Join(snap, id+".tar.gz"): "test",
		}
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
		path := "/api/apps/" + id + "/data-export?download=" + snap
		for _, c := range []*http.Cookie{ownerCookie, adminCookie} {
			resp := call("GET", path, "", c, "")
			if resp.Code != 200 || resp.Body.String() != "test" || !strings.Contains(resp.Header().Get("Content-Disposition"), "first-data-") {
				t.Fatalf("download: %d %v", resp.Code, resp.Header())
			}
		}
		if resp := call("GET", path, "", foreignCookie, ""); resp.Code != 404 || resp.Body.String() == "test" {
			t.Fatal("foreign download")
		}
		if resp := call("GET", path, "", nil, ""); resp.Code != 401 {
			t.Fatal("anonymous download", resp.Code)
		}
	})
	details := call("GET", "/api/apps/"+id+"/deployment-logs?generation=1", "", ownerCookie, "")
	if details.Code != 200 || strings.Contains(details.Body.String(), "secret-app-value") || !strings.Contains(details.Body.String(), "[已隐藏]") {
		t.Fatal("failure logs leaked", details.Body.String())
	}
	if got := call("GET", "/api/apps/"+id+"/deployment-logs?generation=2", "", ownerCookie, "").Code; got != 409 {
		t.Fatal("stale failure generation accepted", got)
	}
	listing := call("GET", "/api/apps", "", foreignCookie, "")
	if listing.Code != 200 || strings.Contains(listing.Body.String(), id) {
		t.Fatal("foreign list leaked application")
	}
	// 取消同样校验会话、同源、所有权与代次；结束排队后立即释放编辑权限。
	cancelInput := strings.ReplaceAll(input, `"slug":"first"`, `"slug":"cancel-test"`)
	cancelCreated := call("POST", "/api/apps", cancelInput, ownerCookie, "http://localhost:8080")
	var cancelResponse struct{ App containerapp.App }
	if cancelCreated.Code != 202 || json.Unmarshal(cancelCreated.Body.Bytes(), &cancelResponse) != nil {
		t.Fatal(cancelCreated.Body.String())
	}
	cancelPath := "/api/apps/" + cancelResponse.App.ID + "/actions"
	for _, attempt := range []struct {
		cookie       *http.Cookie
		origin, body string
		want         int
	}{
		{nil, "http://localhost:8080", `{"action":"cancel","generation":1}`, 401},
		{ownerCookie, "https://attacker.example", `{"action":"cancel","generation":1}`, 403},
		{foreignCookie, "http://localhost:8080", `{"action":"cancel","generation":1}`, 404},
		{ownerCookie, "http://localhost:8080", `{"action":"cancel","generation":2}`, 409},
		{ownerCookie, "http://localhost:8080", `{"action":"cancel","generation":1}`, 202},
	} {
		out := call("POST", cancelPath, attempt.body, attempt.cookie, attempt.origin)
		if out.Code != attempt.want {
			t.Fatalf("cancel permission/version: %d %s", out.Code, out.Body.String())
		}
	}
	cancelled, err := apps.Get(ctx, cancelResponse.App.ID, containerapp.Actor{ID: owner.ID})
	if err != nil || !cancelled.Canceled || cancelled.Status != "error" || cancelled.Action != "" || cancelled.Generation != 1 {
		t.Fatal("pending cancellation did not finish", cancelled, err)
	}
	cancelLog := call("GET", "/api/activity?action=app-cancel", "", ownerCookie, "")
	if cancelLog.Code != 200 || !strings.Contains(cancelLog.Body.String(), `"slug":"cancel-test"`) {
		t.Fatalf("missing cancellation in activity filter: %d %s", cancelLog.Code, cancelLog.Body.String())
	}
	if _, err = db.Exec("DELETE FROM container_apps WHERE id=$1", cancelled.ID); err != nil {
		t.Fatal(err)
	}
	claimed, err := store.ClaimApp(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if claimed.ID != id {
		t.Fatal("cancelled task was claimed")
	}
	if err = store.CancelPendingApp(ctx, claimed); err != nil {
		t.Fatal(err)
	}
	stillClaimed, err := store.App(ctx, id, containerapp.Actor{ID: owner.ID})
	if err != nil || stillClaimed.Status != "deploying" {
		t.Fatal("pending cancel overwrote claimed task", err)
	}
	claimed.ActiveSealed = claimed.Sealed
	if err = store.CompleteApp(ctx, claimed, containerapp.Result{ContainerID: "aaaaaaaaaaaa", ImageID: "test", State: "running"}, ""); err != nil {
		t.Fatal(err)
	}
	log := call("GET", "/api/apps/"+id+"/logs", "", ownerCookie, "")
	if log.Code != 200 || strings.Contains(log.Body.String(), "secret-app-value") {
		t.Fatal("unredacted logs")
	}
	// 公共应用来源的 /api/auth/session 属于应用，而不是后台会话接口。
	req := httptest.NewRequest("GET", "http://stack-nest--app-first.localhost:8080/api/auth/session", nil)
	out := httptest.NewRecorder()
	server.http.Handler.ServeHTTP(out, req)
	if out.Body.String() != "application:/api/auth/session" {
		t.Fatal("app route crossed admin boundary", out.Body.String())
	}
	missing := httptest.NewRequest("GET", "http://stack-nest--app-missing.localhost/", nil)
	out = httptest.NewRecorder()
	server.http.Handler.ServeHTTP(out, missing)
	if out.Code != http.StatusNotFound {
		t.Fatalf("missing app route: %d", out.Code)
	}
	codes := make(chan int, 2)
	var wait sync.WaitGroup
	for range 2 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			codes <- call("POST", "/api/apps/"+id+"/actions", `{"action":"stop","generation":1}`, ownerCookie, "http://localhost:8080").Code
		}()
	}
	wait.Wait()
	close(codes)
	accepted, conflicts := 0, 0
	for code := range codes {
		if code == 202 {
			accepted++
		}
		if code == 409 {
			conflicts++
		}
	}
	if accepted != 1 || conflicts != 1 {
		t.Fatal("concurrent lifecycle requests both accepted")
	}
	claimed, err = store.ClaimApp(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.RecoverApps(ctx); err != nil {
		t.Fatal(err)
	}
	recovered, err := store.ClaimApp(ctx)
	if err != nil || recovered.Generation != claimed.Generation {
		t.Fatal("interrupted job not recovered", err)
	}
	if err = store.CompleteApp(ctx, recovered, containerapp.Result{ContainerID: "aaaaaaaaaaaa", State: "exited"}, ""); err != nil {
		t.Fatal(err)
	}
	t.Run("rollback", func(t *testing.T) {
		actor := containerapp.Actor{ID: owner.ID, Email: owner.Email}
		input := containerapp.Input{Name: "Rollback", Slug: "rollback", Spec: containerapp.Spec{Image: "example/rollback:latest", Port: 3000, MemoryMiB: 64, CPUs: 0.5, DataPath: "/data"}}
		id := ""
		// 同一标签两次部署得到不同内容，回退时必须使用第一份的编号。
		ids := []string{"sha256:" + strings.Repeat("a", 64), "sha256:" + strings.Repeat("b", 64)}
		for i, image := range ids {
			a, e := apps.Save(ctx, id, actor, input, int64(i))
			if e != nil {
				t.Fatal(e)
			}
			if i == 0 {
				id = a.ID
				defer db.Exec("DELETE FROM container_apps WHERE id=$1", id)
			}
			job, e := store.ClaimApp(ctx)
			if e != nil || job.ID != id || job.RollbackImageID != "" {
				t.Fatal("claim", e)
			}
			job.ActiveSealed = job.Sealed
			if e = store.CompleteApp(ctx, job, containerapp.Result{ContainerID: "bbbbbbbbbbbb", ImageID: image, State: "running"}, ""); e != nil {
				t.Fatal(e)
			}
		}
		base := "/api/apps/" + id
		var view struct {
			Rollback *containerapp.RollbackTarget `json:"rollback"`
		}
		resp := call("GET", base+"/deployments", "", adminCookie, "")
		if resp.Code != 200 || json.Unmarshal(resp.Body.Bytes(), &view) != nil || view.Rollback == nil || view.Rollback.Generation != 1 || view.Rollback.ImageID != ids[0] {
			t.Fatal("rollback history", resp.Body.String())
		}
		const valid = `{"expectedGeneration":2,"targetGeneration":1}`
		const origin = "http://localhost:8080"
		for _, c := range []struct {
			cookie       *http.Cookie
			origin, body string
			want         int
		}{
			{nil, origin, valid, 401}, {ownerCookie, "https://other.example", valid, 403}, {foreignCookie, origin, valid, 404},
			{ownerCookie, origin, `{"expectedGeneration":2,"targetGeneration":1,"image":"other/app"}`, 400},
			{ownerCookie, origin, `{"expectedGeneration":1,"targetGeneration":1}`, 409},
			{ownerCookie, origin, `{"expectedGeneration":2,"targetGeneration":2}`, 409},
			{ownerCookie, origin, valid, 202}, {ownerCookie, origin, valid, 409},
		} {
			if got := call("POST", base+"/rollback", c.body, c.cookie, c.origin); got.Code != c.want {
				t.Fatalf("rollback want %d got %d %s", c.want, got.Code, got.Body.String())
			}
		}
		for i := 0; i < 2; i++ {
			if i == 1 {
				if e := store.RecoverApps(ctx); e != nil {
					t.Fatal(e)
				}
			}
			job, e := store.ClaimApp(ctx)
			if e != nil || job.ID != id || job.Generation != 3 || job.RollbackImageID != ids[0] || job.ImageID != ids[1] {
				t.Fatal("lost pinned rollback after claim", i, e)
			}
		}
	})
	// 并发创建由数据库事务保证总额，不能因为页面同时提交而超配。
	quota := make(chan error, 2)
	actor := containerapp.Actor{ID: owner.ID, Email: owner.Email}
	for i := range 2 {
		wait.Add(1)
		go func(i int) {
			defer wait.Done()
			_, err := apps.Save(ctx, "", actor, containerapp.Input{Name: "Quota", Slug: fmt.Sprintf("quota-%d", i), Spec: containerapp.Spec{Image: "example/app:v1", Port: 3000, MemoryMiB: 512, CPUs: 0.5}}, 0)
			quota <- err
		}(i)
	}
	wait.Wait()
	close(quota)
	success := 0
	for err := range quota {
		if err == nil {
			success++
		}
	}
	if success != 1 {
		t.Fatalf("quota over-allocation: %d", success)
	}
	if out := call("DELETE", "/api/users/"+owner.ID, "", adminCookie, "http://localhost:8080"); out.Code != 204 {
		t.Fatalf("delete member: %d %s", out.Code, out.Body.String())
	}
	deletedLog := call("GET", "/api/activity?action=user-delete", "", adminCookie, "")
	if deletedLog.Code != 200 || !strings.Contains(deletedLog.Body.String(), owner.Email) || !strings.Contains(deletedLog.Body.String(), admin.Email) {
		t.Fatalf("missing member deletion in activity filter: %d %s", deletedLog.Code, deletedLog.Body.String())
	}
	transferred, err := store.App(ctx, id, containerapp.Actor{ID: admin.ID, Admin: true})
	if err != nil || transferred.OwnerID != admin.ID {
		t.Fatal("application was lost when removing email", err)
	}
	if got := call("GET", "/api/apps", "", ownerCookie, "").Code; got != 401 {
		t.Fatal("deleted user's session remained valid")
	}
	store.Close()
	out = httptest.NewRecorder()
	server.http.Handler.ServeHTTP(out, req)
	if out.Code != http.StatusServiceUnavailable {
		t.Fatalf("database unavailable: %d", out.Code)
	}
}

// Capacity 为测试提供明确的宿主预算上限。
func (appTestRuntime) Capacity(context.Context) (containerapp.Capacity, error) {
	return containerapp.Capacity{MaxTotalMemoryMiB: 4096}, nil
}

// Progress 模拟当前代次的有界阶段反馈。
func (appTestRuntime) Progress(_ context.Context, _ string, generation int64) (containerapp.Progress, error) {
	return containerapp.Progress{Generation: generation, Stage: "pulling"}, nil
}
