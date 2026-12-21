package httpserver

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"stacknest/server/internal/activity"
	"stacknest/server/internal/auth"
	"stacknest/server/internal/containerapp"
	"stacknest/server/internal/deploytoken"
	"stacknest/server/internal/postgres"
	"stacknest/server/internal/storage"
)

// TestUserAppLimitsIntegration 使用真实 PostgreSQL 验证按用户预算、实例硬上限、超额存量、角色变更与并发隔离。
func TestUserAppLimitsIntegration(t *testing.T) {
	databaseURL := os.Getenv("STACKNEST_TEST_AUTH_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("dedicated auth database required")
	}
	parsed, err := url.Parse(databaseURL)
	if err != nil || parsed.Path != "/stacknest_auth_test" {
		t.Fatal("dedicated auth database required")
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
	if _, err = db.Exec("UPDATE app_limits SET max_apps=12,total_memory_mib=4096,revision=1"); err != nil {
		t.Fatal(err)
	}
	defer db.Exec("UPDATE app_limits SET max_apps=3,total_memory_mib=768,revision=1")

	store, err := postgres.Open(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	secret := "test-only-user-budget-secret-with-thirty-two-bytes"
	mailer := &testMailer{codes: map[string]string{}, sends: map[string]int{}}
	authentication, err := auth.NewService(store, mailer, secret)
	if err != nil {
		t.Fatal(err)
	}
	if err = authentication.BootstrapUsers(ctx, "super@example.com", "alice@example.com"); err != nil {
		t.Fatal(err)
	}
	if err = authentication.SetSuperAdmin(ctx, "super@example.com"); err != nil {
		t.Fatal(err)
	}
	bob, err := authentication.AddUser(ctx, "bob@example.com")
	if err != nil {
		t.Fatal(err)
	}
	alice, _ := store.FindUserByEmail(ctx, "alice@example.com")
	super, _ := store.FindUserByEmail(ctx, "super@example.com")

	root := t.TempDir()
	guard := storage.New(root)
	guard.Read = func(string) (storage.Usage, error) {
		return storage.Usage{TotalBytes: 32 << 30, FreeBytes: 26 << 30}, nil
	}
	events, err := activity.New(root)
	if err != nil {
		t.Fatal(err)
	}
	apps := containerapp.New(store, appTestRuntime{}, secret, guard, events)
	server := New(Config{
		Apps:            apps,
		Storage:         guard,
		AppDeployTokens: store,
		Activity:        events,
		SitesDir:        root,
		WebDir:          root,
	}, nil, authentication)

	// login 通过真实验证码获取会话 Cookie，确保角色以服务端会话为准。
	login := func(email string) *http.Cookie {
		t.Helper()
		if err := authentication.RequestCode(ctx, email); err != nil {
			t.Fatal(err)
		}
		_, token, err := authentication.VerifyCode(ctx, email, mailer.codes[email])
		if err != nil {
			t.Fatal(err)
		}
		return &http.Cookie{Name: sessionCookie, Value: token}
	}
	origin := "http://localhost:18080"
	// call 走完整 HTTP 中间件，覆盖身份、角色、CSRF 和路由。
	call := func(method, path, body string, cookie *http.Cookie, reqOrigin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, origin+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if reqOrigin != "" {
			req.Header.Set("Origin", reqOrigin)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		out := httptest.NewRecorder()
		server.http.Handler.ServeHTTP(out, req)
		return out
	}

	superCookie := login("super@example.com")
	aliceCookie := login("alice@example.com")
	bobCookie := login("bob@example.com")

	// 添加普通管理员和经授权的超管，核对配置指定超管与授权超管的共同权限。
	if out := call("POST", "/api/users", `{"email":"manager@example.com","role":"admin"}`, superCookie, origin); out.Code != 201 {
		t.Fatal("add manager", out.Code, out.Body.String())
	}
	if out := call("POST", "/api/users", `{"email":"delegate@example.com","role":"admin"}`, superCookie, origin); out.Code != 201 {
		t.Fatal("add delegate", out.Code, out.Body.String())
	}
	manager, _ := store.FindUserByEmail(ctx, "manager@example.com")
	delegate, _ := store.FindUserByEmail(ctx, "delegate@example.com")
	if out := call("PUT", "/api/users/"+delegate.ID+"/role", `{"role":"superadmin","expectedRole":"admin"}`, superCookie, origin); out.Code != 200 {
		t.Fatal("grant delegate superadmin", out.Code, out.Body.String())
	}
	managerCookie := login("manager@example.com")
	delegateCookie := login("delegate@example.com")

	// 1. 权限、CSRF 与非法输入边界。
	aliceQuotaPath := "/api/users/" + alice.ID + "/app-limits"
	for _, attempt := range []struct {
		method, path, body, reqOrigin string
		cookie                        *http.Cookie
		want                          int
	}{
		{"GET", "/api/users/app-limits", "", "", nil, 401},
		{"GET", "/api/users/app-limits", "", "", aliceCookie, 403},
		{"GET", "/api/users/app-limits", "", "", managerCookie, 403},
		{"GET", "/api/users/app-limits", "", "", superCookie, 200},
		{"GET", "/api/users/app-limits", "", "", delegateCookie, 200},
		{"GET", aliceQuotaPath, "", "", managerCookie, 403},
		{"GET", aliceQuotaPath, "", "", superCookie, 200},
		{"GET", "/api/users/not-a-uuid/app-limits", "", "", superCookie, 400},
		{"GET", "/api/users/" + uuid.NewString() + "/app-limits", "", "", superCookie, 404},
		{"PUT", aliceQuotaPath, `{"maxApps":5,"totalMemoryMiB":2048,"expectedRevision":0}`, origin, nil, 401},
		{"PUT", aliceQuotaPath, `{"maxApps":5,"totalMemoryMiB":2048,"expectedRevision":0}`, origin, aliceCookie, 403},
		{"PUT", aliceQuotaPath, `{"maxApps":5,"totalMemoryMiB":2048,"expectedRevision":0}`, origin, managerCookie, 403},
		{"PUT", aliceQuotaPath, `{"maxApps":5,"totalMemoryMiB":2048,"expectedRevision":0}`, "https://attacker.example", superCookie, 403},
		{"PUT", "/api/users/" + manager.ID + "/app-limits", `{"maxApps":5,"totalMemoryMiB":2048,"expectedRevision":0}`, origin, superCookie, 409},
		{"PUT", "/api/users/" + super.ID + "/app-limits", `{"maxApps":5,"totalMemoryMiB":2048,"expectedRevision":0}`, origin, superCookie, 409},
		{"PUT", "/api/users/" + delegate.ID + "/app-limits", `{"maxApps":5,"totalMemoryMiB":2048,"expectedRevision":0}`, origin, superCookie, 409},
		{"PUT", aliceQuotaPath, `{"maxApps":0,"totalMemoryMiB":1024,"expectedRevision":0}`, origin, superCookie, 400},
		{"PUT", aliceQuotaPath, `{"maxApps":101,"totalMemoryMiB":1024,"expectedRevision":0}`, origin, superCookie, 400},
		{"PUT", aliceQuotaPath, `{"maxApps":3,"totalMemoryMiB":63,"expectedRevision":0}`, origin, superCookie, 400},
		{"PUT", aliceQuotaPath, `{"maxApps":3,"totalMemoryMiB":131073,"expectedRevision":0}`, origin, superCookie, 400},
		{"PUT", aliceQuotaPath, `{"maxApps":3,"totalMemoryMiB":1024}`, origin, superCookie, 400},
		{"PUT", aliceQuotaPath, `{"useDefault":true,"maxApps":3,"expectedRevision":0}`, origin, superCookie, 400},
		{"PUT", aliceQuotaPath, `{"maxApps":3,"totalMemoryMiB":1024,"expectedRevision":0,"extra":1}`, origin, superCookie, 400},
		{"PUT", "/api/users/" + uuid.NewString() + "/app-limits", `{"maxApps":4,"totalMemoryMiB":1024,"expectedRevision":0}`, origin, superCookie, 404},
	} {
		out := call(attempt.method, attempt.path, attempt.body, attempt.cookie, attempt.reqOrigin)
		if out.Code != attempt.want {
			t.Fatalf("%s %s want %d got %d: %s", attempt.method, attempt.path, attempt.want, out.Code, out.Body.String())
		}
	}

	// 确认部署指定超管（数据库 role=admin）在列表中体现为超管且豁免个人配额。
	var listRes containerapp.UserLimitsList
	if out := call("GET", "/api/users/app-limits", "", superCookie, ""); out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &listRes) != nil {
		t.Fatal("list user limits", out.Code, out.Body.String())
	}
	if listRes.Defaults.MaxApps != 3 || listRes.Defaults.TotalMemoryMiB != 1024 || len(listRes.Users) != 5 {
		t.Fatalf("unexpected defaults or user count: %+v", listRes)
	}
	for _, entry := range listRes.Users {
		if entry.UserID == super.ID && (entry.Role != auth.RoleSuperAdmin || entry.Enforced) {
			t.Fatalf("configured superadmin not recognized: %+v", entry)
		}
		if entry.UserID == alice.ID && (!entry.Enforced || entry.Customized || entry.MaxApps != 3 || entry.TotalMemoryMiB != 1024 || entry.Revision != 0) {
			t.Fatalf("unexpected default user entry: %+v", entry)
		}
	}

	// uploadImage 经由真实镜像包上传接口完成分片写入，用于验证镜像上传入口也受个人预算约束。
	uploadImage := func(cookie *http.Cookie, slug, appID string) string {
		t.Helper()
		const payload = "fake-tar-archive-content"
		uploadID := uuid.NewString()
		meta := map[string]any{
			"id":       uploadID,
			"slug":     slug,
			"fileName": "demo.tar",
			"size":     len(payload),
			"sha256":   fmt.Sprintf("%x", sha256.Sum256([]byte(payload))),
		}
		if appID != "" {
			meta["appId"] = appID
		}
		raw, _ := json.Marshal(meta)
		if out := call("POST", "/api/app-image-uploads", string(raw), cookie, origin); out.Code != 201 {
			t.Fatal("create image upload", out.Code, out.Body.String())
		}
		req := httptest.NewRequest("PATCH", origin+"/api/app-image-uploads/"+uploadID, strings.NewReader(payload))
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("Upload-Offset", "0")
		req.AddCookie(cookie)
		out := httptest.NewRecorder()
		server.http.Handler.ServeHTTP(out, req)
		if out.Code != 200 {
			t.Fatal("patch image upload", out.Code, out.Body.String())
		}
		return uploadID
	}

	// 2. 普通用户默认上限：3 个应用（含空应用、已停止和部署失败应用）与 1024 MiB 内存。
	emptyCreate := call("POST", "/api/apps", `{"empty":true,"name":"Alice Empty","slug":"alice-empty","image":"","port":3000,"memoryMiB":256,"cpus":0.5}`, aliceCookie, origin)
	if emptyCreate.Code != 202 {
		t.Fatal("alice empty app", emptyCreate.Code, emptyCreate.Body.String())
	}
	var emptyView struct{ App containerapp.App }
	_ = json.Unmarshal(emptyCreate.Body.Bytes(), &emptyView)

	stoppedCreate := call("POST", "/api/apps", `{"name":"Alice Stopped","slug":"alice-stopped","image":"example/app:v1","port":3000,"memoryMiB":256,"cpus":0.5}`, aliceCookie, origin)
	if stoppedCreate.Code != 202 {
		t.Fatal("alice stopped app", stoppedCreate.Code, stoppedCreate.Body.String())
	}
	claimed, err := store.ClaimApp(ctx)
	if err != nil {
		t.Fatal(err)
	}
	claimed.ActiveSealed = claimed.Sealed
	if err = store.CompleteApp(ctx, claimed, containerapp.Result{ContainerID: "stop1", ImageID: "img1", State: "exited"}, ""); err != nil {
		t.Fatal(err)
	}
	aliceStoppedID := claimed.ID

	uploadID := uploadImage(aliceCookie, "alice-failed", "")
	failedCreate := call("POST", "/api/apps", fmt.Sprintf(`{"name":"Alice Failed","slug":"alice-failed","image":"","imageUploadId":%q,"port":3000,"memoryMiB":256,"cpus":0.5,"clearRegistry":true}`, uploadID), aliceCookie, origin)
	if failedCreate.Code != 202 {
		t.Fatal("alice upload app", failedCreate.Code, failedCreate.Body.String())
	}
	claimed, err = store.ClaimApp(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.CompleteApp(ctx, claimed, containerapp.Result{}, "failed to start"); err != nil {
		t.Fatal(err)
	}

	// 空应用、停止应用、失败应用均占配额：第 4 个应用无论普通/空应用/镜像包均被拒绝，且不泄露他人信息。
	if out := call("POST", "/api/apps", `{"name":"Alice Fourth","slug":"alice-fourth","image":"example/app:v1","port":3000,"memoryMiB":64,"cpus":0.5}`, aliceCookie, origin); out.Code != 409 {
		t.Fatal("4th regular app exceeded default user count", out.Code, out.Body.String())
	}
	if out := call("POST", "/api/apps", `{"empty":true,"name":"Alice Fourth Empty","slug":"alice-fourth-empty","image":"","port":3000,"memoryMiB":64,"cpus":0.5}`, aliceCookie, origin); out.Code != 409 {
		t.Fatal("4th empty app exceeded default user count", out.Code, out.Body.String())
	}
	beforeImports, _ := os.ReadDir(filepath.Join(root, "app-imports"))
	blockedUpload := uploadImage(aliceCookie, "alice-fourth-img", "")
	if out := call("POST", "/api/apps", fmt.Sprintf(`{"name":"Alice Fourth Img","slug":"alice-fourth-img","image":"","imageUploadId":%q,"port":3000,"memoryMiB":64,"cpus":0.5,"clearRegistry":true}`, blockedUpload), aliceCookie, origin); out.Code != 409 {
		t.Fatal("4th uploaded app exceeded default user count", out.Code, out.Body.String())
	}
	if afterImports, _ := os.ReadDir(filepath.Join(root, "app-imports")); len(afterImports) != len(beforeImports) {
		t.Fatalf("staged image archive leaked after quota rejection: before=%d after=%d", len(beforeImports), len(afterImports))
	}

	// 普通用户在 /api/apps 只看到自己的配额与预留和实例公开限制，不泄露他人和宿主信息。
	aliceList := call("GET", "/api/apps", "", aliceCookie, "")
	var parsedAliceList struct {
		Limits     map[string]int               `json:"limits"`
		UserLimits *containerapp.PersonalLimits `json:"userLimits"`
	}
	if aliceList.Code != 200 || json.Unmarshal(aliceList.Body.Bytes(), &parsedAliceList) != nil || parsedAliceList.UserLimits == nil {
		t.Fatal("alice list missing userLimits", aliceList.Code, aliceList.Body.String())
	}
	if parsedAliceList.UserLimits.UsedApps != 3 || parsedAliceList.UserLimits.ReservedMemoryMiB != 768 || parsedAliceList.UserLimits.MaxApps != 3 || parsedAliceList.UserLimits.TotalMemoryMiB != 1024 || parsedAliceList.UserLimits.Customized {
		t.Fatalf("unexpected alice userLimits: %+v", parsedAliceList.UserLimits)
	}
	if strings.Contains(aliceList.Body.String(), "allocatedMemoryMiB") || strings.Contains(aliceList.Body.String(), "maxTotalMemoryMiB") || strings.Contains(aliceList.Body.String(), "bob@example.com") {
		t.Fatal("alice list leaked private or host fields", aliceList.Body.String())
	}

	// Bob 达到 1024 MiB 内存默认上限后被拦；管理员代管 Bob 的应用仍按 Bob 的配额检查。
	var bobFirst containerapp.App
	for i, slug := range []string{"bob-one", "bob-two"} {
		out := call("POST", "/api/apps", fmt.Sprintf(`{"name":"Bob %d","slug":%q,"image":"example/app:v1","port":3000,"memoryMiB":512,"cpus":0.5}`, i, slug), bobCookie, origin)
		if out.Code != 202 {
			t.Fatal("bob app", out.Code, out.Body.String())
		}
		a, err := store.ClaimApp(ctx)
		if err != nil {
			t.Fatal(err)
		}
		a.ActiveSealed = a.Sealed
		if err = store.CompleteApp(ctx, a, containerapp.Result{ContainerID: slug, ImageID: "img", State: "running"}, ""); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			bobFirst = a
		}
	}
	if out := call("POST", "/api/apps", `{"name":"Bob Three","slug":"bob-three","image":"example/app:v1","port":3000,"memoryMiB":64,"cpus":0.5}`, bobCookie, origin); out.Code != 409 {
		t.Fatal("bob exceeded 1024 MiB default budget", out.Code, out.Body.String())
	}
	// 管理员代管 Bob 的应用：增加内存超额被拒绝，不增量更新和缩减放行。
	if out := call("PUT", "/api/apps/"+bobFirst.ID, fmt.Sprintf(`{"name":"Bob 0","slug":"bob-one","image":"example/app:v2","port":3000,"memoryMiB":640,"cpus":0.5,"generation":%d}`, bobFirst.Generation), managerCookie, origin); out.Code != 409 {
		t.Fatal("admin bypassed owner user memory quota", out.Code, out.Body.String())
	}
	if out := call("PUT", "/api/apps/"+bobFirst.ID, fmt.Sprintf(`{"name":"Bob 0","slug":"bob-one","image":"example/app:v2","port":3000,"memoryMiB":512,"cpus":0.5,"generation":%d}`, bobFirst.Generation), managerCookie, origin); out.Code != 202 {
		t.Fatal("admin non-increasing update blocked", out.Code, out.Body.String())
	}
	claimed, _ = store.ClaimApp(ctx)
	claimed.ActiveSealed = claimed.Sealed
	_ = store.CompleteApp(ctx, claimed, containerapp.Result{ContainerID: "bob-one", ImageID: "img2", State: "running"}, "")

	// 3. 管理员本人的应用不受普通用户 3 个 / 1024 MiB 限制，仅受实例预算约束。
	var managerApps []containerapp.App
	for i := 0; i < 4; i++ {
		out := call("POST", "/api/apps", fmt.Sprintf(`{"name":"Mgr %d","slug":"mgr-%d","image":"example/app:v1","port":3000,"memoryMiB":512,"cpus":0.5}`, i, i), managerCookie, origin)
		if out.Code != 202 {
			t.Fatalf("admin app %d blocked by user quota: %d %s", i, out.Code, out.Body.String())
		}
		a, err := store.ClaimApp(ctx)
		if err != nil {
			t.Fatal(err)
		}
		a.ActiveSealed = a.Sealed
		if err = store.CompleteApp(ctx, a, containerapp.Result{ContainerID: fmt.Sprintf("mgr-%d", i), ImageID: "img", State: "running"}, ""); err != nil {
			t.Fatal(err)
		}
		managerApps = append(managerApps, a)
	}
	if out := call("GET", "/api/apps", "", managerCookie, ""); out.Code != 200 || strings.Contains(out.Body.String(), `"userLimits"`) {
		t.Fatal("admin list should not include personal userLimits", out.Code, out.Body.String())
	}

	// 4. 拒绝低于已用量的自定义预算；自定义配额不提前占用实例，实例硬上限仍生效。
	if out := call("PUT", aliceQuotaPath, `{"maxApps":2,"totalMemoryMiB":1024,"expectedRevision":0}`, superCookie, origin); out.Code != 409 {
		t.Fatal("custom maxApps below usage accepted", out.Code, out.Body.String())
	}
	if out := call("PUT", aliceQuotaPath, `{"maxApps":3,"totalMemoryMiB":512,"expectedRevision":0}`, superCookie, origin); out.Code != 409 {
		t.Fatal("custom totalMemoryMiB below usage accepted", out.Code, out.Body.String())
	}
	// 授权超管调整 Alice 到 5 应用 / 2048 MiB；部署指定超管调整 Bob 到 5 应用 / 3072 MiB（合计 5120 > 实例 4096）。
	if out := call("PUT", aliceQuotaPath, `{"maxApps":5,"totalMemoryMiB":2048,"expectedRevision":0}`, delegateCookie, origin); out.Code != 200 || !strings.Contains(out.Body.String(), `"revision":1`) || !strings.Contains(out.Body.String(), `"customized":true`) {
		t.Fatal("delegate set alice custom limits", out.Code, out.Body.String())
	}
	bobQuotaPath := "/api/users/" + bob.ID + "/app-limits"
	if out := call("PUT", bobQuotaPath, `{"maxApps":5,"totalMemoryMiB":3072,"expectedRevision":0}`, superCookie, origin); out.Code != 200 {
		t.Fatal("bob custom limits should not pre-allocate instance", out.Code, out.Body.String())
	}
	// Alice 现在可以新建第 4 个应用（总计 4 应用、1280 MiB），但当前全实例总内存已用 768+1024+2048=3840，最多再加 256。
	if out := call("POST", "/api/apps", `{"name":"Alice Four","slug":"alice-four","image":"example/app:v1","port":3000,"memoryMiB":512,"cpus":0.5}`, aliceCookie, origin); out.Code != 409 {
		t.Fatal("instance hard memory ceiling bypassed", out.Code, out.Body.String())
	}
	// 实例内存 3840 + 256 = 4096 刚好放行，但 Bob 再建 64 MiB 仍被实例硬上限拦截（尽管 Bob 个人还有 2048 MiB 余量）。
	if out := call("POST", "/api/apps", `{"name":"Alice Four","slug":"alice-four","image":"example/app:v1","port":3000,"memoryMiB":256,"cpus":0.5}`, aliceCookie, origin); out.Code != 202 {
		t.Fatal("alice 4th app within custom & instance limits failed", out.Code, out.Body.String())
	}
	claimed, _ = store.ClaimApp(ctx)
	claimed.ActiveSealed = claimed.Sealed
	_ = store.CompleteApp(ctx, claimed, containerapp.Result{ContainerID: "a4", ImageID: "img", State: "running"}, "")
	if out := call("POST", "/api/apps", `{"name":"Bob Over Instance","slug":"bob-over-inst","image":"example/app:v1","port":3000,"memoryMiB":64,"cpus":0.5}`, bobCookie, origin); out.Code != 409 {
		t.Fatal("instance ceiling did not block bob", out.Code, out.Body.String())
	}

	// 提高实例总预算以便继续验证恢复默认、超额存量与回归场景。
	if _, err = db.Exec("UPDATE app_limits SET max_apps=30,total_memory_mib=8192 WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	// 再给 Alice 扩容其中一个应用到 512 MiB，使其总计 4 应用、1280 MiB（同时超过默认应用数 3 与默认内存 1024）。
	if out := call("PUT", "/api/apps/"+aliceStoppedID, `{"name":"Alice Stopped","slug":"alice-stopped","image":"example/app:v2","port":3000,"memoryMiB":512,"cpus":0.5,"generation":1}`, aliceCookie, origin); out.Code != 202 {
		t.Fatal("alice expand under custom budget", out.Code, out.Body.String())
	}
	claimed, _ = store.ClaimApp(ctx)
	claimed.ActiveSealed = claimed.Sealed
	_ = store.CompleteApp(ctx, claimed, containerapp.Result{ContainerID: "stop1", ImageID: "img2", State: "running"}, "")

	// 5. 恢复默认：允许对已超额用户恢复默认（版本号递增，拒绝 ABA 旧版本 0）；存量超额允许不增量更新、缩减、令牌部署和删除，禁止继续增额。
	if out := call("PUT", aliceQuotaPath, `{"useDefault":true,"expectedRevision":1}`, superCookie, origin); out.Code != 200 || !strings.Contains(out.Body.String(), `"revision":2`) || !strings.Contains(out.Body.String(), `"customized":false`) {
		t.Fatal("reset alice to default failed", out.Code, out.Body.String())
	}
	if out := call("PUT", aliceQuotaPath, `{"maxApps":6,"totalMemoryMiB":2048,"expectedRevision":0}`, superCookie, origin); out.Code != 409 {
		t.Fatal("stale rev 0 accepted after reset (ABA)", out.Code, out.Body.String())
	}
	// 超额状态：禁止新建第 5 个应用，禁止把 512 MiB 涨到 640 MiB。
	if out := call("POST", "/api/apps", `{"name":"Alice Five","slug":"alice-five","image":"example/app:v1","port":3000,"memoryMiB":64,"cpus":0.5}`, aliceCookie, origin); out.Code != 409 {
		t.Fatal("over-quota user created new app", out.Code, out.Body.String())
	}
	if out := call("PUT", "/api/apps/"+aliceStoppedID, `{"name":"Alice Stopped","slug":"alice-stopped","image":"example/app:v3","port":3000,"memoryMiB":640,"cpus":0.5,"generation":2}`, aliceCookie, origin); out.Code != 409 {
		t.Fatal("over-quota user increased memory", out.Code, out.Body.String())
	}
	// 超额状态：不增量更新放行。
	if out := call("PUT", "/api/apps/"+aliceStoppedID, `{"name":"Alice Stopped","slug":"alice-stopped","image":"example/app:v3","port":3000,"memoryMiB":512,"cpus":0.5,"generation":2}`, aliceCookie, origin); out.Code != 202 {
		t.Fatal("over-quota non-increasing update rejected", out.Code, out.Body.String())
	}
	claimed, _ = store.ClaimApp(ctx)
	claimed.ActiveSealed = claimed.Sealed
	_ = store.CompleteApp(ctx, claimed, containerapp.Result{ContainerID: "stop1", ImageID: "img3", State: "running"}, "")
	// 超额状态：缩减空应用内存放行（缩减后仍为 1152 MiB > 1024 MiB）。
	if out := call("PUT", "/api/apps/"+emptyView.App.ID, `{"empty":true,"name":"Alice Empty","slug":"alice-empty","image":"","port":3000,"memoryMiB":128,"cpus":0.5,"generation":1}`, aliceCookie, origin); out.Code != 202 {
		t.Fatal("over-quota shrink rejected", out.Code, out.Body.String())
	}
	// 超额状态：自动部署 Token 为空应用上传镜像包（不增内存）放行。
	tokenRes := call("POST", "/api/apps/"+emptyView.App.ID+"/deploy-tokens", `{"name":"AI over quota"}`, aliceCookie, origin)
	var cred struct {
		Token  deploytoken.Token
		Secret string
	}
	if tokenRes.Code != 201 || json.Unmarshal(tokenRes.Body.Bytes(), &cred) != nil || !cred.Token.CanUploadImage {
		t.Fatal("create empty app token", tokenRes.Code, tokenRes.Body.String())
	}
	reqID := uuid.NewString()
	const tarBytes = "over-quota-token-tar"
	metaJSON, _ := json.Marshal(map[string]any{
		"id":                 reqID,
		"fileName":           "app.tar",
		"size":               len(tarBytes),
		"sha256":             fmt.Sprintf("%x", sha256.Sum256([]byte(tarBytes))),
		"expectedGeneration": 2,
	})
	if out := deployRequest(server, "POST", appDeployPrefix+"uploads", cred.Secret, metaJSON); out.Code != 201 {
		t.Fatal("token upload create", out.Code, out.Body.String())
	}
	if out := deployRequest(server, "PATCH", appDeployPrefix+"uploads/"+reqID, cred.Secret, []byte(tarBytes)); out.Code != 200 {
		t.Fatal("token upload patch", out.Code, out.Body.String())
	}
	deployBody, _ := json.Marshal(map[string]any{
		"image":              "",
		"imageUploadId":      reqID,
		"requestId":          reqID,
		"expectedGeneration": 2,
	})
	if out := deployRequest(server, "POST", appDeployPrefix+"deploy", cred.Secret, deployBody); out.Code != 202 {
		t.Fatal("over-quota token archive deploy rejected", out.Code, out.Body.String())
	}
	claimed, _ = store.ClaimApp(ctx)
	claimed.ActiveSealed = claimed.Sealed
	_ = store.CompleteApp(ctx, claimed, containerapp.Result{ContainerID: "e1", ImageID: "img-e1", State: "running"}, "")
	// 超额状态：删除应用放行。
	if out := call("POST", "/api/apps/"+aliceStoppedID+"/actions", `{"action":"delete","generation":3}`, aliceCookie, origin); out.Code != 202 {
		t.Fatal("over-quota delete rejected", out.Code, out.Body.String())
	}
	claimed, _ = store.ClaimApp(ctx)
	_ = store.CompleteApp(ctx, claimed, containerapp.Result{}, "")

	// 5b. 仅应用数量超额（4/3）但内存仍有余量时，禁止提升内存；降到数量上限（3/3）后允许增至内存限额。
	erin, err := authentication.AddUser(ctx, "erin@example.com")
	if err != nil {
		t.Fatal(err)
	}
	erinCookie := login("erin@example.com")
	erinQuotaPath := "/api/users/" + erin.ID + "/app-limits"
	if out := call("PUT", erinQuotaPath, `{"maxApps":4,"totalMemoryMiB":1024,"expectedRevision":0}`, superCookie, origin); out.Code != 200 {
		t.Fatal("set erin custom limits", out.Code, out.Body.String())
	}
	erinApps := make([]containerapp.App, 0, 4)
	for i := range 4 {
		out := call("POST", "/api/apps", fmt.Sprintf(`{"empty":true,"name":"Erin %d","slug":"erin-%d","image":"","port":3000,"memoryMiB":128,"cpus":0.5}`, i, i), erinCookie, origin)
		if out.Code != 202 {
			t.Fatalf("erin app %d: %d %s", i, out.Code, out.Body.String())
		}
		var v struct{ App containerapp.App }
		_ = json.Unmarshal(out.Body.Bytes(), &v)
		erinApps = append(erinApps, v.App)
	}
	// 恢复默认后 Erin 为 4/3 应用、512/1024 MiB 内存：数量超额但内存有 512 MiB 余量。
	if out := call("PUT", erinQuotaPath, `{"useDefault":true,"expectedRevision":1}`, superCookie, origin); out.Code != 200 {
		t.Fatal("reset erin to default", out.Code, out.Body.String())
	}
	if out := call("PUT", "/api/apps/"+erinApps[0].ID, `{"empty":true,"name":"Erin 0","slug":"erin-0","image":"","port":3000,"memoryMiB":256,"cpus":0.5,"generation":1}`, erinCookie, origin); out.Code != 409 {
		t.Fatal("count-only over-quota user allowed to increase memory", out.Code, out.Body.String())
	}
	if out := call("PUT", "/api/apps/"+erinApps[0].ID, `{"empty":true,"name":"Erin 0","slug":"erin-0","image":"","port":3000,"memoryMiB":128,"cpus":0.5,"generation":1}`, erinCookie, origin); out.Code != 202 {
		t.Fatal("count-only over-quota same-memory update blocked", out.Code, out.Body.String())
	}
	if out := call("PUT", "/api/apps/"+erinApps[0].ID, `{"empty":true,"name":"Erin 0","slug":"erin-0","image":"","port":3000,"memoryMiB":64,"cpus":0.5,"generation":2}`, erinCookie, origin); out.Code != 202 {
		t.Fatal("count-only over-quota shrink blocked", out.Code, out.Body.String())
	}
	// 删除 1 个应用回到 3/3（等于数量上限、未超出，总内存 320 MiB），允许提升内存直至 1024 MiB，但超 1024 MiB 仍被拦截。
	if out := call("POST", "/api/apps/"+erinApps[3].ID+"/actions", `{"action":"delete","generation":1}`, erinCookie, origin); out.Code != 202 {
		t.Fatal("delete erin 4th app", out.Code, out.Body.String())
	}
	claimed, _ = store.ClaimApp(ctx)
	_ = store.CompleteApp(ctx, claimed, containerapp.Result{}, "")
	if out := call("PUT", "/api/apps/"+erinApps[1].ID, `{"empty":true,"name":"Erin 1","slug":"erin-1","image":"","port":3000,"memoryMiB":832,"cpus":0.5,"generation":1}`, erinCookie, origin); out.Code != 202 {
		t.Fatal("at-limit user blocked from raising memory up to budget", out.Code, out.Body.String())
	}
	if out := call("PUT", "/api/apps/"+erinApps[2].ID, `{"empty":true,"name":"Erin 2","slug":"erin-2","image":"","port":3000,"memoryMiB":192,"cpus":0.5,"generation":1}`, erinCookie, origin); out.Code != 409 {
		t.Fatal("at-limit user exceeded memory budget", out.Code, out.Body.String())
	}

	// 6. 角色变化后规则立即生效。
	// 6a. 管理员（已有 4 应用 / 2048 MiB）降级为普通用户后，受默认 3 / 1024 限制，但已有应用允许不增量更新。
	if out := call("PUT", "/api/users/"+manager.ID+"/role", `{"role":"user","expectedRole":"admin"}`, superCookie, origin); out.Code != 200 {
		t.Fatal("demote manager", out.Code, out.Body.String())
	}
	demotedManagerCookie := login("manager@example.com")
	if out := call("POST", "/api/apps", `{"name":"Mgr Five","slug":"mgr-five","image":"example/app:v1","port":3000,"memoryMiB":64,"cpus":0.5}`, demotedManagerCookie, origin); out.Code != 409 {
		t.Fatal("demoted admin bypassed user quota", out.Code, out.Body.String())
	}
	if out := call("PUT", "/api/apps/"+managerApps[0].ID, `{"name":"Mgr 0","slug":"mgr-0","image":"example/app:v2","port":3000,"memoryMiB":640,"cpus":0.5,"generation":1}`, demotedManagerCookie, origin); out.Code != 409 {
		t.Fatal("demoted admin increased memory over default quota", out.Code, out.Body.String())
	}
	if out := call("PUT", "/api/apps/"+managerApps[0].ID, `{"name":"Mgr 0","slug":"mgr-0","image":"example/app:v2","port":3000,"memoryMiB":512,"cpus":0.5,"generation":1}`, demotedManagerCookie, origin); out.Code != 202 {
		t.Fatal("demoted admin non-increasing update blocked", out.Code, out.Body.String())
	}
	claimed, _ = store.ClaimApp(ctx)
	claimed.ActiveSealed = claimed.Sealed
	_ = store.CompleteApp(ctx, claimed, containerapp.Result{ContainerID: "mgr-0", ImageID: "img2", State: "running"}, "")
	// 降级后缩减已有运行应用的内存也应放行（即使总预留仍超默认上限）。
	if out := call("PUT", "/api/apps/"+managerApps[0].ID, `{"name":"Mgr 0","slug":"mgr-0","image":"example/app:v3","port":3000,"memoryMiB":256,"cpus":0.5,"generation":2}`, demotedManagerCookie, origin); out.Code != 202 {
		t.Fatal("demoted admin active app shrink blocked", out.Code, out.Body.String())
	}
	claimed, _ = store.ClaimApp(ctx)
	claimed.ActiveSealed = claimed.Sealed
	claimed.MemoryMiB = 256
	_ = store.CompleteApp(ctx, claimed, containerapp.Result{ContainerID: "mgr-0", ImageID: "img3", State: "running"}, "")

	// 6b. 普通用户（已有 3 应用）升为管理员后不再受普通用户上限限制。
	if out := call("PUT", "/api/users/"+alice.ID+"/role", `{"role":"admin","expectedRole":"user"}`, superCookie, origin); out.Code != 200 {
		t.Fatal("promote alice", out.Code, out.Body.String())
	}
	promotedAliceCookie := login("alice@example.com")
	if out := call("POST", "/api/apps", `{"name":"Alice Admin App","slug":"alice-admin-app","image":"example/app:v1","port":3000,"memoryMiB":256,"cpus":0.5}`, promotedAliceCookie, origin); out.Code != 202 {
		t.Fatal("promoted admin still blocked by user quota", out.Code, out.Body.String())
	}
	claimed, _ = store.ClaimApp(ctx)
	claimed.ActiveSealed = claimed.Sealed
	_ = store.CompleteApp(ctx, claimed, containerapp.Result{ContainerID: "aa", ImageID: "img", State: "running"}, "")

	// 6c. 撤销授权超管后，数据库事务内直接拒绝其配额修改请求。
	if out := call("PUT", "/api/users/"+delegate.ID+"/role", `{"role":"admin","expectedRole":"superadmin"}`, superCookie, origin); out.Code != 200 {
		t.Fatal("revoke delegate superadmin", out.Code, out.Body.String())
	}
	if _, err = store.UpdateUserAppLimits(ctx, containerapp.UserLimitsUpdate{
		TargetUserID:     bob.ID,
		ActorID:          delegate.ID,
		SuperAdminEmail:  super.Email,
		Limits:           containerapp.Limits{MaxApps: 6, TotalMemoryMiB: 2048},
		ExpectedRevision: 1,
	}); !errors.Is(err, containerapp.ErrForbidden) {
		t.Fatalf("revoked superadmin modified user quota: %v", err)
	}

	// 7. 并发控制：相同 expectedRevision 并发更新（含更新与恢复默认竞争）只允许一条成功。
	var wait sync.WaitGroup
	codes := make(chan int, 2)
	for i := range 2 {
		wait.Add(1)
		go func(i int) {
			defer wait.Done()
			payload := `{"maxApps":6,"totalMemoryMiB":2048,"expectedRevision":1}`
			if i == 1 {
				payload = `{"useDefault":true,"expectedRevision":1}`
			}
			codes <- call("PUT", bobQuotaPath, payload, superCookie, origin).Code
		}(i)
	}
	wait.Wait()
	close(codes)
	codeCounts := map[int]int{}
	for code := range codes {
		codeCounts[code]++
	}
	if codeCounts[200] != 1 || codeCounts[409] != 1 {
		t.Fatalf("concurrent user quota overwrite: %+v", codeCounts)
	}

	// 8. 并发创建应用受个人配额严格串行约束；并发新建与收紧自定义预算之间保持一致，不能出现自定义预算低于已用量。
	charlie, err := authentication.AddUser(ctx, "charlie@example.com")
	if err != nil {
		t.Fatal(err)
	}
	charlieActor := containerapp.Actor{ID: charlie.ID, Email: charlie.Email}
	for i := range 2 {
		if _, err := apps.Save(ctx, "", charlieActor, containerapp.Input{Name: "C", Slug: fmt.Sprintf("charlie-%d", i), Spec: containerapp.Spec{Image: "example/app:v1", Port: 3000, MemoryMiB: 128, CPUs: 0.5}}, 0); err != nil {
			t.Fatal(err)
		}
	}
	// Charlie 还剩 1 个默认名额，并发建 2 个应用时只允许成功 1 个。
	createOutcomes := make(chan error, 2)
	for i := range 2 {
		wait.Add(1)
		go func(i int) {
			defer wait.Done()
			_, err := apps.Save(ctx, "", charlieActor, containerapp.Input{Name: "Race", Slug: fmt.Sprintf("charlie-race-%d", i), Spec: containerapp.Spec{Image: "example/app:v1", Port: 3000, MemoryMiB: 128, CPUs: 0.5}}, 0)
			createOutcomes <- err
		}(i)
	}
	wait.Wait()
	close(createOutcomes)
	createdCount := 0
	for err := range createOutcomes {
		if err == nil {
			createdCount++
		}
	}
	if createdCount != 1 {
		t.Fatalf("concurrent user app count overcommitted: %d", createdCount)
	}

	// Dave 已有 1 个应用：并发新建第 2 个应用与超管将 Dave 自定义上限收紧为 1 个，两者最多只能一个成功。
	dave, err := authentication.AddUser(ctx, "dave@example.com")
	if err != nil {
		t.Fatal(err)
	}
	daveActor := containerapp.Actor{ID: dave.ID, Email: dave.Email}
	if _, err := apps.Save(ctx, "", daveActor, containerapp.Input{Name: "D0", Slug: "dave-0", Spec: containerapp.Spec{Image: "example/app:v1", Port: 3000, MemoryMiB: 128, CPUs: 0.5}}, 0); err != nil {
		t.Fatal(err)
	}
	var appErr, limitErr error
	wait.Add(2)
	go func() {
		defer wait.Done()
		_, appErr = apps.Save(ctx, "", daveActor, containerapp.Input{Name: "D1", Slug: "dave-1", Spec: containerapp.Spec{Image: "example/app:v1", Port: 3000, MemoryMiB: 128, CPUs: 0.5}}, 0)
	}()
	go func() {
		defer wait.Done()
		_, limitErr = store.UpdateUserAppLimits(ctx, containerapp.UserLimitsUpdate{
			TargetUserID:     dave.ID,
			ActorID:          super.ID,
			SuperAdminEmail:  super.Email,
			Limits:           containerapp.Limits{MaxApps: 1, TotalMemoryMiB: 256},
			ExpectedRevision: 0,
		})
	}()
	wait.Wait()
	daveView, err := store.UserAppLimits(ctx, dave.ID, super.Email)
	if err != nil {
		t.Fatal(err)
	}
	switch {
	case appErr == nil && errors.Is(limitErr, containerapp.ErrQuota):
		if daveView.UsedApps != 2 || daveView.Customized {
			t.Fatalf("unexpected state when app save won: %+v", daveView)
		}
	case limitErr == nil && errors.Is(appErr, containerapp.ErrQuota):
		if daveView.UsedApps != 1 || !daveView.Customized || daveView.MaxApps != 1 {
			t.Fatalf("unexpected state when limit update won: %+v", daveView)
		}
	default:
		t.Fatalf("expected exactly one success and one ErrQuota: appErr=%v limitErr=%v", appErr, limitErr)
	}

	// 9. 操作日志记录自定义与恢复默认，普通用户不可见他人预算调整。
	superLogs := call("GET", "/api/activity?action=app-limits", "", superCookie, "")
	if superLogs.Code != 200 || !strings.Contains(superLogs.Body.String(), "alice@example.com") || !strings.Contains(superLogs.Body.String(), "恢复") {
		t.Fatalf("missing user quota audit events: %d %s", superLogs.Code, superLogs.Body.String())
	}
	bobLogs := call("GET", "/api/activity?action=app-limits", "", bobCookie, "")
	var bobPage activity.Page
	if bobLogs.Code != 200 || json.Unmarshal(bobLogs.Body.Bytes(), &bobPage) != nil || bobPage.Total != 0 {
		t.Fatalf("normal user saw superadmin quota audit logs: %d %s", bobLogs.Code, bobLogs.Body.String())
	}
}
