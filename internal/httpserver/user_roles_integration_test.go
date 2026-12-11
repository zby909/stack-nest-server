package httpserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"stacknest/server/internal/activity"
	"stacknest/server/internal/auth"
	"stacknest/server/internal/generated"
	"stacknest/server/internal/postgres"
)

// TestRoleChangesIntegration 使用真实数据库验证角色提升、撤销凭证、越权与并发冲突。
func TestRoleChangesIntegration(t *testing.T) {
	raw := os.Getenv("STACKNEST_TEST_AUTH_DATABASE_URL")
	if raw == "" {
		t.Skip("dedicated auth database required")
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Path != "/stacknest_auth_test" {
		t.Fatal("dedicated auth database required")
	}
	ctx := context.Background()
	db, err := sql.Open("pgx", raw)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("TRUNCATE auth_users CASCADE"); err != nil {
		t.Fatal(err)
	}
	store, err := postgres.Open(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	mailer := &testMailer{codes: map[string]string{}, sends: map[string]int{}}
	authentication, err := auth.NewService(store, mailer, "test-only-secret-with-at-least-thirty-two-bytes")
	if err != nil {
		t.Fatal(err)
	}
	if err = authentication.BootstrapUsers(ctx, "super@example.com", "member@example.com"); err != nil {
		t.Fatal(err)
	}
	if err = authentication.SetSuperAdmin(ctx, "super@example.com"); err != nil {
		t.Fatal(err)
	}
	audit, err := activity.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	server := New(Config{SitesDir: t.TempDir(), WebDir: t.TempDir(), Activity: audit}, nil, authentication)
	// login 走真实验证码交换，记录的 Cookie 不写入测试输出。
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
	// call 覆盖身份、同源保护及路由，而非直接调用角色存储方法。
	call := func(method, path, body string, cookie *http.Cookie, origin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://localhost:18080"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		out := httptest.NewRecorder()
		server.http.Handler.ServeHTTP(out, req)
		return out
	}
	origin := "http://localhost:18080"
	superCookie, oldCookie := login("super@example.com"), login("member@example.com")
	super, _ := store.FindUserByEmail(ctx, "super@example.com")
	member, _ := store.FindUserByEmail(ctx, "member@example.com")
	path := "/api/users/" + member.ID + "/role"
	promote := `{"role":"admin","expectedRole":"user"}`
	demote := `{"role":"user","expectedRole":"admin"}`
	for _, attempt := range []struct {
		cookie             *http.Cookie
		path, body, origin string
		status             int
	}{
		{nil, path, promote, origin, 401}, {oldCookie, path, promote, origin, 403},
		{superCookie, path, promote, "https://attacker.example", 403},
		{superCookie, path, `{"role":"superadmin","expectedRole":"user"}`, origin, 400},
		{superCookie, path, `{"role":"admin","expectedRole":"admin"}`, origin, 400},
		{superCookie, "/api/users/" + super.ID + "/role", demote, origin, 403},
	} {
		if out := call("PUT", attempt.path, attempt.body, attempt.cookie, attempt.origin); out.Code != attempt.status {
			t.Fatalf("role boundary: %d %s", out.Code, out.Body.String())
		}
	}
	now := time.Now()
	if err = store.SaveChallenge(ctx, member.ID, "old-code-hash", now, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if out := call("PUT", path, promote, superCookie, origin); out.Code != 200 {
		t.Fatal("promote", out.Body.String())
	}
	if out := call("GET", "/api/auth/session", "", oldCookie, ""); out.Code != 401 {
		t.Fatal("old session survived promotion")
	}
	if err = store.ExchangeChallenge(ctx, member.ID, "old-code-hash", "forbidden-token", now, now.Add(time.Hour)); !errors.Is(err, auth.ErrInvalidCode) {
		t.Fatal("old challenge survived", err)
	}
	if out := call("PUT", path, promote, superCookie, origin); out.Code != 409 {
		t.Fatal("stale promotion accepted")
	}
	adminCookie := login("member@example.com")
	if out := call("GET", "/api/users", "", adminCookie, ""); out.Code != 200 {
		t.Fatal("new admin cannot list users")
	}
	if out := call("PUT", path, demote, adminCookie, origin); out.Code != 403 {
		t.Fatal("ordinary admin changed roles")
	}
	if out := call("PUT", path, demote, superCookie, origin); out.Code != 200 {
		t.Fatal("demotion failed")
	}
	if out := call("GET", "/api/auth/session", "", adminCookie, ""); out.Code != 401 {
		t.Fatal("admin session survived demotion")
	}
	userCookie := login("member@example.com")
	if out := call("GET", "/api/users", "", userCookie, ""); out.Code != 403 {
		t.Fatal("demoted account retained admin access")
	}
	// 同一旧角色提交两次时，数据库锁保证仅一条操作成功。
	codes := make(chan int, 2)
	var wait sync.WaitGroup
	for range 2 {
		wait.Add(1)
		go func() { defer wait.Done(); codes <- call("PUT", path, promote, superCookie, origin).Code }()
	}
	wait.Wait()
	close(codes)
	counts := map[int]int{}
	for code := range codes {
		counts[code]++
	}
	if counts[200] != 1 || counts[409] != 1 {
		t.Fatal("concurrent role update", counts)
	}
	events, err := audit.Query(ctx, activity.Query{IsAdmin: true, Page: 1, PageSize: 20, Action: "user-role"})
	if err != nil || events.Total != 3 {
		t.Fatal("missing role audit", events.Total, err)
	}
	if mailer.inviteCalls != 0 {
		t.Fatal("role update sent invitations")
	}

	// 超管逐级授予和撤销，原来的账号、项目及部署指定的超管不变。
	grant := `{"expectedRole":"admin","role":"superadmin"}`
	revoke := `{"expectedRole":"superadmin","role":"admin"}`
	adminCookie = login(member.Email)
	if out := call("PUT", path, grant, adminCookie, origin); out.Code != 403 {
		t.Fatal("admin granted superadmin")
	}
	if out := call("PUT", path, grant, superCookie, origin); out.Code != 200 || !strings.Contains(out.Body.String(), `"role":"superadmin"`) {
		t.Fatal("grant superadmin failed", out.Code)
	}
	if out := call("PUT", path, grant, superCookie, origin); out.Code != 409 {
		t.Fatal("outdated grant was accepted")
	}
	if out := call("GET", "/api/auth/session", "", adminCookie, ""); out.Code != 401 {
		t.Fatal("old admin session survived elevation")
	}
	delegateCookie := login(member.Email)
	restarted, err := auth.NewService(store, mailer, "test-only-secret-with-at-least-thirty-two-bytes")
	if err != nil || restarted.BootstrapUsers(ctx, super.Email, "") != nil || restarted.SetSuperAdmin(ctx, super.Email) != nil {
		t.Fatal("restart with additional superadmin failed")
	}
	if current, err := restarted.CurrentUser(ctx, delegateCookie.Value); err != nil || current.Role != auth.RoleSuperAdmin || restarted.CanManageSuperAdmins(current) {
		t.Fatal("delegated privileges did not persist")
	}
	if out := call("POST", "/api/users", `{"email":"audited@example.com","role":"admin"}`, delegateCookie, origin); out.Code != 201 {
		t.Fatal("delegated superadmin could not add administrator")
	}
	audited, err := store.FindUserByEmail(ctx, "audited@example.com")
	if err != nil {
		t.Fatal(err)
	}
	otherPath := "/api/users/" + audited.ID + "/role"
	for _, attempt := range []struct{ target, body string }{
		{path, revoke}, {"/api/users/" + super.ID + "/role", revoke}, {otherPath, grant},
	} {
		if out := call("PUT", attempt.target, attempt.body, delegateCookie, origin); out.Code != 403 {
			t.Fatal("delegate changed superadmin status", out.Code)
		}
	}
	for _, change := range []string{demote, promote} {
		if out := call("PUT", otherPath, change, delegateCookie, origin); out.Code != 200 {
			t.Fatal("delegate could not manage administrator", out.Code)
		}
	}
	// 只记录已知账号的验证结果，不保存登录凭据，也不混入同一邮箱下其他账号的记录。
	body := `{"email":"audited@example.com","code":"12345678"}`
	failed := call("POST", "/api/auth/verify", body, nil, origin)
	unknown := call("POST", "/api/auth/verify", strings.Replace(body, "audited@", "missing@", 1), nil, origin)
	if failed.Code != 400 || unknown.Code != 400 || failed.Body.String() != unknown.Body.String() {
		t.Fatal("verification revealed account existence")
	}
	if err = authentication.RequestCode(ctx, audited.Email); err != nil {
		t.Fatal(err)
	}
	verified := call("POST", "/api/auth/verify", strings.Replace(body, "12345678", mailer.codes[audited.Email], 1), nil, origin)
	if verified.Code != 200 {
		t.Fatal("login for activity test failed", verified.Code)
	}
	auditedCookie := verified.Result().Cookies()[0]
	// summary 通过用户列表同时检查角色保护、授权能力与登录摘要可见性。
	summary := func(cookie *http.Cookie, canGrant bool) generated.AuthUser {
		t.Helper()
		out := call("GET", "/api/users", "", cookie, "")
		var list generated.UserListResponse
		if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &list) != nil || list.CanManageSuperAdmins != canGrant || len(list.Users) != 3 {
			t.Fatal("unexpected user list")
		}
		var result generated.AuthUser
		for _, entry := range list.Users {
			if entry.RoleProtected == nil || *entry.RoleProtected != (entry.Id == super.ID) {
				t.Fatal("incorrect deployment protection")
			}
			if cookie == auditedCookie && entry.Id != audited.ID && (entry.ActiveSessions != nil || entry.LastLoginAt != nil) {
				t.Fatal("admin received another account's session summary")
			}
			if entry.Id == audited.ID {
				result = entry
			}
		}
		return result
	}
	for _, cookie := range []*http.Cookie{auditedCookie, delegateCookie, superCookie} {
		entry := summary(cookie, cookie == superCookie)
		if entry.ActiveSessions == nil || *entry.ActiveSessions != 1 || entry.LastLoginAt == nil {
			t.Fatal("missing session summary")
		}
	}
	for range 2 {
		if out := call("POST", "/api/auth/logout", "", auditedCookie, origin); out.Code != 204 {
			t.Fatal("logout failed")
		}
	}
	if entry := summary(superCookie, true); entry.ActiveSessions == nil || *entry.ActiveSessions != 0 || entry.LastLoginAt == nil {
		t.Fatal("logout lost latest login time or kept active session")
	}
	query := "/api/activity?actorId=" + audited.ID + "&category=auth"
	out := call("GET", query, "", delegateCookie, "")
	var page activity.Page
	if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &page) != nil || page.Total != 3 || len(page.Events) != 3 ||
		page.Events[0].Action != "logout" || page.Events[1].Status != "succeeded" || page.Events[2].Status != "failed" ||
		strings.Contains(out.Body.String(), auditedCookie.Value) || strings.Contains(out.Body.String(), mailer.codes[audited.Email]) {
		t.Fatal("incorrect login audit history")
	}
	if out := call("PUT", path, revoke, superCookie, origin); out.Code != 200 {
		t.Fatal("failed to revoke superadmin")
	}
	if out := call("GET", query, "", delegateCookie, ""); out.Code != 401 {
		t.Fatal("revoked superadmin session survived")
	}
	if out := call("GET", query, "", login(member.Email), ""); out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &page) != nil || page.Total != 0 || len(page.Events) != 0 {
		t.Fatal("ordinary admin could inspect login history")
	}
	if _, err := store.ChangeUserRole(ctx, auth.RoleChange{ActorID: member.ID, TargetID: audited.ID, Expected: auth.RoleAdmin, Role: auth.RoleUser, SuperAdminEmail: super.Email}); !errors.Is(err, auth.ErrForbidden) {
		t.Fatal("a revoked operator was able to change roles")
	}
	if _, err := store.AddAdministrator(ctx, "not-added@example.com", member.ID, super.Email); !errors.Is(err, auth.ErrForbidden) {
		t.Fatal("a revoked operator was able to add an administrator")
	}
}
