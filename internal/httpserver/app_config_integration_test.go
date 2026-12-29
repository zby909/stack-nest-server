package httpserver

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"stacknest/server/internal/auth"
	"stacknest/server/internal/containerapp"
	"stacknest/server/internal/deployclient"
	"stacknest/server/internal/deploytoken"
	"stacknest/server/internal/postgres"
	"stacknest/server/internal/storage"
)

// TestAppConfigIntegration 通过管理会话签发权限，真实跑 CLI、上传、数据库和队列，运行器使用内存替身。
func TestAppConfigIntegration(t *testing.T) {
	dsn := os.Getenv("STACKNEST_TEST_AUTH_DATABASE_URL")
	if dsn == "" {
		t.Skip("temporary auth database required")
	}
	parsed, err := url.Parse(dsn)
	if err != nil || parsed.Path != "/stacknest_auth_test" {
		t.Fatal("dedicated test database required")
	}
	ctx := t.Context()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("TRUNCATE auth_users CASCADE"); err != nil {
		t.Fatal(err)
	}
	store, err := postgres.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const secret = "test-only-config-fixture-at-least-32-bytes"
	mailer := &testMailer{codes: map[string]string{}, sends: map[string]int{}}
	login, err := auth.NewService(store, mailer, secret)
	if err != nil {
		t.Fatal(err)
	}
	if err = login.BootstrapUsers(ctx, "admin@example.com", "owner@example.com"); err != nil {
		t.Fatal(err)
	}
	owner, err := store.FindUserByEmail(ctx, "owner@example.com")
	if err != nil {
		t.Fatal(err)
	}
	other, err := login.AddUser(ctx, "other@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err = login.RequestCode(ctx, owner.Email); err != nil {
		t.Fatal(err)
	}
	_, cookie, err := login.VerifyCode(ctx, owner.Email, mailer.codes[owner.Email])
	if err != nil {
		t.Fatal("fixture login failed")
	}
	root := t.TempDir()
	runtime := automationRuntime{operations: make(chan containerapp.Operation, 10)}
	apps := containerapp.New(store, runtime, secret, storage.New(root), nil)
	actor := containerapp.Actor{ID: owner.ID, Email: owner.Email}
	initial := containerapp.Spec{Port: 3000, MemoryMiB: 128, CPUs: 0.5, HealthPath: "/old", DataPath: "/old", Env: map[string]string{"KEEP": "secret-app-value", "DROP": "old-private-value", "EDIT": "before"}}
	app, err := apps.Save(ctx, "", actor, containerapp.Input{Name: "Settings", Slug: "settings", Empty: true, Spec: initial}, 0)
	if err != nil {
		t.Fatal(err)
	}
	s := New(Config{Apps: apps, Storage: storage.New(root), DeployTokens: store, AppDeployTokens: store, SitesDir: root, WebDir: root}, nil, login)
	server := httptest.NewServer(s.http.Handler)
	defer server.Close()
	t.Setenv("STACKNEST_URL", server.URL)
	// manage 使用自动部署以外的登录会话，仅在这里创建和撤销凭据。
	manage := func(method, suffix, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "/api/apps/"+app.ID+"/deploy-tokens"+suffix, strings.NewReader(body))
		r.Host = "localhost:8080"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", "http://localhost:8080")
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
		w := httptest.NewRecorder()
		s.http.Handler.ServeHTTP(w, r)
		return w
	}
	// issue 确认创建响应、持久化权限和每次认证结果一致。
	issue := func(body string, allowed bool) (string, deploytoken.Grant) {
		t.Helper()
		w := manage("POST", "", body)
		var cred struct {
			Token  deploytoken.Token
			Secret string
		}
		if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &cred) != nil || cred.Token.CanConfigure != allowed {
			t.Fatal("issue configure permission", w.Code)
		}
		hash, _ := deploytoken.Hash(cred.Secret)
		g, err := store.AuthenticateDeployToken(ctx, hash)
		if err != nil || g.CanConfigure != allowed || g.AppID != app.ID {
			t.Fatal("incorrect stored permission")
		}
		return cred.Secret, g
	}
	for _, body := range []string{`{"name":"ambiguous","canConfigure":false,"canConfigure":true}`, `{"name":"alias","CanConfigure":true}`, `{"name":"unknown","canEdit":true}`} {
		if w := manage("POST", "", body); w.Code != 400 {
			t.Fatal("ambiguous permission accepted")
		}
	}
	legacy, _ := issue(`{"name":"legacy"}`, false)
	ordinary, _ := issue(`{"name":"plain","imageSource":"both"}`, false)
	plain, grant := issue(`{"name":"config","imageSource":"both","canConfigure":true}`, true)
	listed := manage("GET", "", "")
	if listed.Code != 200 || strings.Count(listed.Body.String(), `"canConfigure":true`) != 1 || strings.Contains(listed.Body.String(), plain) {
		t.Fatal("incorrect token list")
	}
	// safe 检查用户可见输出，失败时只报断言位置，绝不打印响应或配置。
	safe := func(text string) {
		t.Helper()
		for _, v := range []string{plain, legacy, ordinary, "secret-app-value", "old-private-value", "registry-secret-value", "private-argument", "private-config", "configMAC", `"envPatch"`, `"configPatch"`, `"cmd"`, `"entrypoint"`} {
			if strings.Contains(text, v) {
				t.Fatal("private configuration or credential in output")
			}
		}
	}
	// post 按原始协议验证权限、参数和回执冲突。
	post := func(token, body string, want int) {
		t.Helper()
		w := deployRequest(s, "POST", appDeployPrefix+"deploy", token, []byte(body))
		safe(w.Body.String())
		if w.Code != want {
			t.Fatalf("deployment status %d, want %d", w.Code, want)
		}
	}
	for _, key := range []string{legacy, ordinary, plain} {
		w := deployRequest(s, "GET", appDeployPrefix+"app", key, nil)
		safe(w.Body.String())
		if w.Code != 200 || !strings.Contains(w.Body.String(), fmt.Sprintf(`"canConfigure":%t`, key == plain)) {
			t.Fatal("missing capability")
		}
	}
	prefix := `{"image":"example/app:v1","expectedGeneration":1,"requestId":"` + uuid.NewString() + `",`
	for _, key := range []string{legacy, ordinary} {
		post(key, prefix+`"configPatch":{"port":9000}}`, 403)
	}
	for _, invalid := range []string{`null`, `{}`, `{"env":{"K":"secret-app-value"}}`, `{"envPatch":{"K":123}}`, `{"port":0}`, `{"cmd":[""]}`, `{"dataPath":"/proc"}`, `{"extraDataPaths":["/old/child"]}`, `{"memoryMiB":512}`, `{"registry":null}`, `{"port":8080,"port":9000}`, `{"healthPath":"//other"}`} {
		post(plain, prefix+`"configPatch":`+invalid+`}`, 400)
	}
	post(plain, prefix+`"configPatch":{"port":9000},"configPatch":{"port":8000}}`, 400)
	post(plain, prefix+`"configPatch":{"port":9000},"ConfigMAC":"private-config"}`, 400)
	if _, err = db.Exec("UPDATE deploy_tokens SET can_configure=false WHERE id=$1", grant.ID); err != nil {
		t.Fatal(err)
	}
	update := containerapp.ImageUpdate{ExpectedGeneration: 1, RequestID: uuid.NewString(), Image: "example/app:v1", ConfigPatch: json.RawMessage(`{"port":3131}`)}
	if _, err = apps.DeployImage(ctx, grant, update); !errors.Is(err, deploytoken.ErrInvalid) {
		t.Fatal("transaction accepted a stale configure grant")
	}
	if _, err = db.Exec("UPDATE deploy_tokens SET can_configure=true WHERE id=$1", grant.ID); err != nil {
		t.Fatal(err)
	}
	// baseline 使用密文逐字节检查回滚，排除仅恢复可见字段的情况。
	baseline := func(generation int64) containerapp.App {
		t.Helper()
		a, err := apps.Get(ctx, app.ID, actor)
		if err != nil || a.Generation != generation || a.PreviousSealed != "" {
			t.Fatal("unexpected generation or leftover recovery snapshot")
		}
		safe(a.Error)
		return a
	}
	before := baseline(1)
	pending, err := apps.DeployImage(ctx, grant, update)
	if err != nil || pending.Generation != 2 || pending.PreviousSealed != before.Sealed {
		t.Fatal("missing recovery snapshot")
	}
	if _, err = apps.Cancel(ctx, app.ID, actor, 2); err != nil || baseline(2).Sealed != before.Sealed {
		t.Fatal("canceled patch was retained")
	}
	workerCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); apps.Run(workerCtx) }()
	defer func() { stop(); <-done }()
	t.Setenv("STACKNEST_DEPLOY_TOKEN", plain)
	patchFile := filepath.Join(root, "private-config.json")
	archive := filepath.Join(root, "demo.tar")
	if err = os.WriteFile(archive, automationArchive(t, 1024), 0600); err != nil {
		t.Fatal(err)
	}
	// runCLI 将补丁放入私有文件，只允许进程通过路径读取。
	runCLI := func(want int, patch string, args ...string) string {
		t.Helper()
		if err := os.WriteFile(patchFile, []byte(patch), 0600); err != nil {
			t.Fatal(err)
		}
		var out, diag bytes.Buffer
		args = append(args, "--config-file", patchFile)
		if args[0] == "deploy" {
			args = append(args, "--timeout", "15s")
		}
		code := deployclient.Main(ctx, append([]string{"app"}, args...), &out, &diag)
		safe(out.String() + diag.String())
		if code != want {
			t.Fatalf("CLI %s exit=%d, want %d", args[0], code, want)
		}
		return out.String()
	}
	// operation 未触发任务时有界失败，避免测试卡住。
	operation := func(generation int64) containerapp.Spec {
		t.Helper()
		select {
		case op := <-runtime.operations:
			if op.Generation != generation || op.ID != app.ID {
				t.Fatal("wrong operation")
			}
			return op.Spec
		case <-time.After(time.Second):
			t.Fatal("operation missing")
		}
		return containerapp.Spec{}
	}
	const failure = `{"port":9876,"envPatch":{"KEEP":null,"NEW":"registry-secret-value"},"cmd":["private-argument"]}`
	runCLI(1, failure, "deploy", "--image", "example/app:bad", "--expected-generation", "2")
	if operation(3).Port != 9876 || baseline(3).Sealed != before.Sealed || !baseline(3).AcceptsArchive() {
		t.Fatal("first failed deployment changed empty settings")
	}
	if _, err = apps.State(ctx, baseline(3)); !errors.Is(err, containerapp.ErrNotFound) {
		t.Fatal("empty app exposed runtime after first deployment failure")
	}
	if _, err = apps.Queue(ctx, app.ID, actor, "start", 3); !errors.Is(err, containerapp.ErrInvalid) {
		t.Fatal("failed first deployment allowed start")
	}
	const patch = `{"port":3131,"dataPath":"/data","extraDataPaths":["/cache"],"healthPath":"/ready","cmd":["serve","private-argument"],"entrypoint":["/boot"],"envPatch":{"EDIT":"","NEW":"registry-secret-value","DROP":null}}`
	report := runCLI(0, patch, "check", "--file", archive, "--expected-generation", "3")
	if !strings.Contains(report, `"port": 3131`) || baseline(3).Sealed != before.Sealed || len(runtime.operations) != 0 {
		t.Fatal("preflight changed the target or ignored merged port")
	}
	request := uuid.NewString()
	args := []string{"deploy", "--file", archive, "--request-id", request, "--expected-generation", "3"}
	for range 2 {
		runCLI(0, patch, args...)
	}
	op := operation(4)
	if v, ok := op.Env["EDIT"]; !ok || v != "" || len(op.Env) != 3 || op.Env["KEEP"] != "secret-app-value" || op.Env["NEW"] != "registry-secret-value" || !slices.Equal(op.Cmd, []string{"serve", "private-argument"}) || !slices.Equal(op.Entrypoint, []string{"/boot"}) || op.Port != 3131 || op.HealthPath != "/ready" || op.DataPath != "/data" || !slices.Equal(op.ExtraDataPaths, []string{"/cache"}) || op.MemoryMiB != 128 || op.CPUs != 0.5 {
		t.Fatal("incorrect first archive settings")
	}
	accepted := baseline(4)
	archiveBody := `{"image":"","imageUploadId":"` + request + `","requestId":"` + request + `","expectedGeneration":3`
	post(plain, archiveBody+`}`, 409)
	post(plain, archiveBody+`,"configPatch":{"port":3131}}`, 409)
	runCLI(1, `{"port":9000}`, args...)
	if baseline(4).Sealed != accepted.Sealed || len(runtime.operations) != 0 {
		t.Fatal("archive replay queued more than once")
	}
	var receipt string
	if err = db.QueryRow("SELECT row_to_json(r)::text FROM app_deploy_requests r WHERE app_id=$1 AND length(config_mac)=64", app.ID).Scan(&receipt); err != nil {
		t.Fatal("missing configuration receipt")
	}
	safe(receipt)
	request = uuid.NewString()
	args = []string{"deploy", "--image", "example/app:v2", "--request-id", request, "--expected-generation", "4"}
	runCLI(0, `{"cmd":[],"envPatch":{"EDIT":"changed"},"healthPath":""}`, args...)
	runCLI(0, `{"envPatch":{"EDIT":"changed"},"healthPath":"","cmd":[]}`, args...)
	op = operation(5)
	if len(op.Cmd) != 0 || len(op.Entrypoint) != 1 || op.HealthPath != "" || op.DataPath != "/data" || len(op.ExtraDataPaths) != 1 || op.Env["EDIT"] != "changed" || op.Env["KEEP"] != "secret-app-value" || op.Env["NEW"] != "registry-secret-value" || op.Registry != nil {
		t.Fatal("partial registry patch replaced omitted settings")
	}
	accepted = baseline(5)
	registryBody := `{"image":"example/app:v2","requestId":"` + request + `","expectedGeneration":4`
	post(plain, registryBody+`}`, 409)
	post(ordinary, registryBody+`}`, 409)
	post(plain, archiveBody+`,"configPatch":`+patch+`}`, 409)
	post(plain, registryBody+`,"configPatch":{"cmd":[],"envPatch":{"EDIT":"other"},"healthPath":""}}`, 409)
	post(plain, `{"image":"other/app:v1","expectedGeneration":5,"requestId":"`+uuid.NewString()+`","configPatch":{"port":3030}}`, 400)
	if len(runtime.operations) != 0 {
		t.Fatal("registry replay queued more than once")
	}
	runCLI(1, failure, "deploy", "--image", "example/app:bad", "--expected-generation", "5")
	if operation(6).Port != 9876 || baseline(6).Sealed != accepted.Sealed {
		t.Fatal("failed update lost previous configuration")
	}
	history, _, err := apps.History(ctx, app.ID, actor)
	if err != nil || len(history) != 5 {
		t.Fatal("duplicate or missing deployment history")
	}
	historyJSON, _ := json.Marshal(history)
	safe(string(historyJSON))
	if w := manage("DELETE", "/"+grant.ID, ""); w.Code != 204 {
		t.Fatal("revoke", w.Code)
	}
	post(plain, registryBody+`}`, 401)
	update.ExpectedGeneration = 6
	if _, err = apps.DeployImage(ctx, grant, update); !errors.Is(err, deploytoken.ErrInvalid) {
		t.Fatal("transaction accepted a revoked grant")
	}
	newPlain, newGrant := issue(`{"name":"transfer","imageSource":"both","canConfigure":true}`, true)
	if _, err = db.Exec("UPDATE container_apps SET owner_user_id=$2 WHERE id=$1", app.ID, other.ID); err != nil {
		t.Fatal(err)
	}
	post(newPlain, registryBody+`}`, 401)
	if _, err = store.SaveAppImage(ctx, accepted, newGrant, update); !errors.Is(err, deploytoken.ErrInvalid) {
		t.Fatal("transaction accepted previous owner's grant")
	}
}
