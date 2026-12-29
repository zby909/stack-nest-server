package httpserver

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"stacknest/server/internal/auth"
	"stacknest/server/internal/containerapp"
	"stacknest/server/internal/deployclient"
	"stacknest/server/internal/deploytoken"
	"stacknest/server/internal/postgres"
	"stacknest/server/internal/project"
	"stacknest/server/internal/storage"
)

// automationArchive 生成带有真实层摘要的 docker save 样本，可跨越分片边界。
func automationArchive(t *testing.T, size int) []byte {
	t.Helper()
	// pack 逐条写入归档，外层清单与内层文件共用同一格式。
	pack := func(files map[string][]byte) []byte {
		var buf bytes.Buffer
		w := tar.NewWriter(&buf)
		for name, data := range files {
			if err := w.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(data))}); err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write(data); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	layer := pack(map[string][]byte{"file": bytes.Repeat([]byte("X"), size)})
	cfg := []byte(fmt.Sprintf(`{"os":"linux","architecture":"amd64","rootfs":{"type":"layers","diff_ids":["sha256:%x"]},"config":{"ExposedPorts":{"3131/tcp":{}}}}`, sha256.Sum256(layer)))
	name := fmt.Sprintf("%x.json", sha256.Sum256(cfg))
	return pack(map[string][]byte{name: cfg, "demo/layer.tar": layer, "manifest.json": []byte(fmt.Sprintf(`[{"Config":"%s","Layers":["demo/layer.tar"]}]`, name))})
}

type automationRuntime struct {
	appTestRuntime
	operations chan containerapp.Operation
}

// Operate 记录实际收到的配置，模拟候选失败和旧容器恢复，不接触 Docker。
func (r automationRuntime) Operate(_ context.Context, op containerapp.Operation) (containerapp.Result, error) {
	r.operations <- op
	result := containerapp.Result{State: "running", ContainerID: "aaaaaaaaaaaa", ImageID: "image-fixture"}
	if strings.HasSuffix(op.Spec.Image, ":bad") {
		return result, errors.New("健康检查失败 secret-app-value registry-secret-value")
	}
	return result, nil
}

// TestAppAutomationIntegration 使用真实数据库、邮箱会话、HTTP、任务队列和 CLI 验证完整授权与幂等流程。
func TestAppAutomationIntegration(t *testing.T) {
	databaseURL := os.Getenv("STACKNEST_TEST_AUTH_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("STACKNEST_TEST_AUTH_DATABASE_URL is not set")
	}
	if !strings.Contains(databaseURL, "/stacknest_auth_test") {
		t.Fatal("dedicated auth test database required")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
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
	secret := "integration-fixture-with-at-least-thirty-two-bytes"
	mailer := &testMailer{codes: map[string]string{}, sends: map[string]int{}}
	login, err := auth.NewService(store, mailer, secret)
	if err != nil {
		t.Fatal(err)
	}
	if err = login.BootstrapUsers(ctx, "admin@example.com", "owner@example.com"); err != nil {
		t.Fatal(err)
	}
	owner, _ := store.FindUserByEmail(ctx, "owner@example.com")
	admin, _ := store.FindUserByEmail(ctx, "admin@example.com")
	other, err := login.AddUser(ctx, "other@example.com")
	if err != nil {
		t.Fatal(err)
	}
	runtime := automationRuntime{operations: make(chan containerapp.Operation, 10)}
	root := t.TempDir()
	apps := containerapp.New(store, runtime, secret, storage.New(root), nil)
	actor := containerapp.Actor{ID: owner.ID, Email: owner.Email}
	input := containerapp.Input{Name: "CI app", Slug: "ci-app", Spec: containerapp.Spec{Image: "example/app:v1", Port: 3000, MemoryMiB: 128, CPUs: 0.5, DataPath: "/app/data", HealthPath: "/health", Env: map[string]string{"SECRET": "secret-app-value"}, Registry: &containerapp.Registry{Username: "fixture-user", Password: "registry-secret-value"}}}
	app, err := apps.Save(ctx, "", actor, input, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE container_apps SET status='ready',action='',active_sealed=sealed WHERE id=$1", app.ID); err != nil {
		t.Fatal(err)
	}
	s := New(Config{Apps: apps, Storage: storage.New(root), DeployTokens: store, AppDeployTokens: store, SitesDir: root, WebDir: root}, nil, login)
	// session 经邮箱验证码创建真实会话。
	session := func(user auth.User) *http.Cookie {
		t.Helper()
		if err := login.RequestCode(ctx, user.Email); err != nil {
			t.Fatal(err)
		}
		_, plain, err := login.VerifyCode(ctx, user.Email, mailer.codes[user.Email])
		if err != nil {
			t.Fatal(err)
		}
		return &http.Cookie{Name: sessionCookie, Value: plain}
	}
	ownerCookie, otherCookie := session(owner), session(other)
	// manage 保留同源检查，凭据管理不能由 Bearer 或其他项目用户调用。
	manage := func(method, path, body string, cookie *http.Cookie, origin bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Host = "localhost:8080"
		r.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		if origin {
			r.Header.Set("Origin", "http://localhost:8080")
		}
		w := httptest.NewRecorder()
		s.http.Handler.ServeHTTP(w, r)
		return w
	}
	for _, check := range []struct {
		cookie *http.Cookie
		status int
	}{{ownerCookie, 200}, {otherCookie, 404}, {nil, 401}} {
		out := manage("GET", "/api/apps/"+app.ID+"/deployments", "", check.cookie, true)
		if out.Code != check.status {
			t.Fatal("history authorization", out.Code, out.Body.String())
		}
	}
	path := "/api/apps/" + app.ID + "/deploy-tokens"
	for _, check := range []struct {
		method string
		cookie *http.Cookie
		origin bool
		code   int
	}{
		{"GET", nil, true, 401}, {"GET", otherCookie, true, 404}, {"POST", otherCookie, true, 404}, {"POST", ownerCookie, false, 403},
	} {
		if w := manage(check.method, path, `{"name":"CI"}`, check.cookie, check.origin); w.Code != check.code {
			t.Fatalf("management boundary %s: %d %s", check.method, w.Code, w.Body.String())
		}
	}
	created := manage("POST", path, `{"name":"CI"}`, ownerCookie, true)
	var credential struct {
		Token  deploytoken.Token
		Secret string
	}
	if created.Code != 201 || json.Unmarshal(created.Body.Bytes(), &credential) != nil || credential.Secret == "" || credential.Token.CanPublish {
		t.Fatal("create token", created.Code, created.Body.String())
	}
	plain := credential.Secret
	hash, _ := deploytoken.Hash(plain)
	grant, err := store.AuthenticateDeployToken(ctx, hash)
	if err != nil || grant.AppID != app.ID || grant.ProjectID != "" {
		t.Fatal("invalid app grant", err)
	}
	if w := manage("GET", path, "", ownerCookie, true); w.Code != 200 || strings.Contains(w.Body.String(), plain) || strings.Contains(w.Body.String(), hash) {
		t.Fatal("token metadata leaked", w.Body.String())
	}
	if w := deployRequest(s, "GET", appDeployPrefix+"app", plain, nil); w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "secret-app-value") {
		t.Fatal("status", w.Code, w.Body.String())
	}
	for _, path := range []string{deployPrefix + "project", "/api/apps/" + app.ID, "/api/network"} {
		if w := deployRequest(s, "GET", path, plain, nil); w.Code != 401 {
			t.Fatal("app token escaped", path, w.Code)
		}
	}
	p := project.Project{ID: "static-fixture", OwnerID: owner.ID, Name: "Static", Slug: "static-fixture", Status: "draft", CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err = store.Create(ctx, p); err != nil {
		t.Fatal(err)
	}
	staticToken, staticPlain, _ := deploytoken.New(p.ID, "Static", 30, false)
	if err = store.CreateDeployToken(ctx, staticToken, owner); err != nil {
		t.Fatal(err)
	}
	if w := deployRequest(s, "GET", appDeployPrefix+"app", staticPlain, nil); w.Code != 401 {
		t.Fatal("static token deployed app", w.Code)
	}
	for _, body := range []string{
		`{"image":"different/app:v2","expectedGeneration":1,"requestId":"` + uuid.NewString() + `"}`,
		`{"image":"example/app","expectedGeneration":1,"requestId":"` + uuid.NewString() + `"}`,
		`{"image":"example/app:v2","expectedGeneration":1,"requestId":"bad"}`,
		`{"image":"example/app:v2","expectedGeneration":1,"requestId":"` + uuid.NewString() + `","env":{"SECRET":"changed"}}`,
		`{"image":"example/app:v2","expectedGeneration":1,"requestId":"` + uuid.NewString() + `","dataPath":"/other"}`,
		`{"image":"example/app:v2","expectedGeneration":1,"requestId":"` + uuid.NewString() + `","extraDataPaths":["/other"]}`,
		`{"image":"example/app:v2","expectedGeneration":1,"requestId":"` + uuid.NewString() + `","port":8080}`,
		`{"image":"example/app:v2","expectedGeneration":1,"requestId":"` + uuid.NewString() + `","appId":"` + uuid.NewString() + `"}`,
	} {
		if w := deployRequest(s, "POST", appDeployPrefix+"deploy", plain, []byte(body)); w.Code != 400 {
			t.Fatal("unsafe update accepted", w.Code, w.Body.String())
		}
	}
	request := containerapp.ImageUpdate{Image: "example/app:v2", ExpectedGeneration: 1, RequestID: uuid.NewString()}
	body, _ := json.Marshal(request)
	var wait sync.WaitGroup
	for range 5 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			w := deployRequest(s, "POST", appDeployPrefix+"deploy", plain, body)
			if w.Code != 202 {
				t.Errorf("duplicate POST: %d %s", w.Code, w.Body.String())
			}
		}()
	}
	wait.Wait()
	updated, err := apps.Get(ctx, app.ID, actor)
	if err != nil || updated.Generation != 2 || updated.Image != "example/app:v2" {
		t.Fatal("duplicate queue", updated.Generation, err)
	}
	workerCtx, stopWorker := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); apps.Run(workerCtx) }()
	defer func() { stopWorker(); <-done }()
	// waitStatus 等待后台完成指定状态，不使用固定长等待。
	waitStatus := func(status string) {
		t.Helper()
		deadline := time.Now().Add(6 * time.Second)
		for time.Now().Before(deadline) {
			current, e := apps.Get(ctx, app.ID, actor)
			if e == nil && current.Status == status {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("worker did not reach", status)
	}
	waitStatus("ready")
	op := <-runtime.operations
	if op.Spec.Port != 3000 || op.Spec.MemoryMiB != 128 || op.Spec.CPUs != 0.5 || op.Spec.DataPath != "/app/data" || op.Spec.HealthPath != "/health" || op.Spec.Env["SECRET"] != "secret-app-value" || op.Spec.Registry.Password != "registry-secret-value" {
		t.Fatal("existing config changed")
	}
	if w := deployRequest(s, "POST", appDeployPrefix+"deploy", plain, body); w.Code != 202 {
		t.Fatal("completed request replay failed", w.Code)
	}
	history, _, err := apps.History(ctx, app.ID, actor)
	if err != nil || len(history) != 2 || history[0].Generation != 2 || history[0].Source != "automation" || history[0].Status != "succeeded" || history[0].Image != request.Image {
		t.Fatal("automation history duplicated or incorrect", history, err)
	}
	request.RequestID = uuid.NewString()
	body, _ = json.Marshal(request)
	if w := deployRequest(s, "POST", appDeployPrefix+"deploy", plain, body); w.Code != 409 {
		t.Fatal("stale baseline overwritten", w.Code)
	}
	httpServer := httptest.NewServer(s.http.Handler)
	defer httpServer.Close()
	t.Setenv("STACKNEST_URL", httpServer.URL)
	t.Setenv("STACKNEST_DEPLOY_TOKEN", plain)
	var output, progress bytes.Buffer
	if code := deployclient.Main(ctx, []string{"app", "deploy", "--image", "example/app:bad", "--timeout", "15s"}, &output, &progress); code != 1 || !strings.Contains(output.String(), `"status": "error"`) || strings.Contains(output.String()+progress.String(), "secret-app-value") || strings.Contains(output.String()+progress.String(), "registry-secret-value") {
		t.Fatal("CLI failure reporting", code, output.String(), progress.String())
	}
	<-runtime.operations
	output.Reset()
	progress.Reset()
	if code := deployclient.Main(ctx, []string{"app", "wait", "--generation", "2", "--timeout", "1s"}, &output, &progress); code != 1 {
		t.Fatal("CLI followed later generation", code)
	}
	output.Reset()
	progress.Reset()
	if code := deployclient.Main(ctx, []string{"app", "deploy", "--image", "example/app:v3", "--timeout", "15s"}, &output, &progress); code != 0 || !strings.Contains(output.String(), `"status": "ready"`) || !strings.Contains(output.String(), `"generation": 4`) {
		t.Fatal("CLI successful readiness", code, output.String(), progress.String())
	}
	if op := <-runtime.operations; op.Spec.Image != "example/app:v3" || len(runtime.operations) != 0 {
		t.Fatal("unexpected extra deployment")
	}
	t.Run("empty-app-cli", func(t *testing.T) {
		if w := deployRequest(s, "POST", appDeployPrefix+"uploads", plain, []byte("{}")); w.Code != 403 {
			t.Fatal("registry grant can upload", w.Code)
		}
		empty := manage("POST", "/api/apps", `{"name":"Local","slug":"local-test","empty":true,"image":"","port":3131,"memoryMiB":128,"cpus":0.5,"healthPath":"/healthy","env":{"KEY":"private-env-value"}}`, ownerCookie, true)
		var view struct{ App containerapp.App }
		if empty.Code != 202 || json.Unmarshal(empty.Body.Bytes(), &view) != nil || view.App.Status != "empty" || view.App.Generation != 1 || view.App.Image != "" || view.App.Action != "" {
			t.Fatal("empty app", empty.Code, empty.Body.String())
		}
		id := view.App.ID
		if history, _, e := apps.History(ctx, id, actor); e != nil || len(history) != 0 {
			t.Fatal("empty app has deployment", e)
		}
		if _, e := apps.Queue(ctx, id, actor, "start", 1); e == nil {
			t.Fatal("empty app accepted start")
		}
		if _, e := apps.Save(ctx, "", actor, containerapp.Input{Name: "Bad", Slug: "bad", Spec: containerapp.Spec{Image: "upload://" + uuid.NewString() + "/bad.tar", Port: 3000, MemoryMiB: 128, CPUs: 0.5}}, 0); e == nil {
			t.Fatal("accepted forged upload")
		}
		tokens := "/api/apps/" + id + "/deploy-tokens"
		issued := manage("POST", tokens, `{"name":"AI local"}`, ownerCookie, true)
		var cred struct {
			Token  deploytoken.Token
			Secret string
		}
		if issued.Code != 201 || json.Unmarshal(issued.Body.Bytes(), &cred) != nil || !cred.Token.CanUploadImage {
			t.Fatal("missing local grant", issued.Code)
		}
		if w := deployRequest(s, "POST", appDeployPrefix+"deploy", cred.Secret, body); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "--file") {
			t.Fatal("upload token switched to registry")
		}
		t.Setenv("STACKNEST_DEPLOY_TOKEN", cred.Secret)
		file := filepath.Join(t.TempDir(), "demo.tar")
		if e := os.WriteFile(file, automationArchive(t, 4<<20), 0600); e != nil {
			t.Fatal(e)
		}
		var report, diagnostics bytes.Buffer
		if code := deployclient.Main(ctx, []string{"app", "check", "--file", file, "--expected-generation", "1"}, &report, &diagnostics); code != 0 || len(runtime.operations) != 0 || strings.Contains(report.String(), "private-env-value") {
			t.Fatal("archive preflight failed or submitted an operation", code)
		}
		requestID := uuid.NewString()
		args := []string{"app", "deploy", "--file", file, "--timeout", "25s", "--expected-generation", "1", "--request-id", requestID}
		for range 2 {
			var out, progress bytes.Buffer
			code := deployclient.Main(ctx, args, &out, &progress)
			var ack deployclient.Application
			if code != 0 || json.Unmarshal(out.Bytes(), &ack) != nil || ack.Status != "ready" || ack.AppID != id || ack.Generation != 2 || ack.Port != 3131 || !ack.CanUploadImage || strings.Contains(out.String(), "private-env-value") || strings.Contains(out.String()+progress.String(), cred.Secret) {
				t.Fatalf("archive receipt failed code=%d status=%s gen=%d: %s", code, ack.Status, ack.Generation, strings.ReplaceAll(progress.String(), cred.Secret, "[hidden]"))
			}
		}
		if len(runtime.operations) != 1 {
			t.Fatal("replayed submission", len(runtime.operations))
		}
		op := <-runtime.operations
		ref, ok := containerapp.ArchiveID(op.Spec.Image)
		if !ok || op.Spec.Port != 3131 || op.Spec.Env["KEY"] != "private-env-value" || op.ImageID != "" || op.Spec.Registry != nil || op.Spec.HealthPath != "/healthy" {
			t.Fatal("changed settings or wrong image")
		}
		if _, e := os.Stat(filepath.Join(root, "app-imports", ref+".tar")); !os.IsNotExist(e) {
			t.Fatal("staging file left", e)
		}
		if h, _, e := apps.History(ctx, id, actor); e != nil || len(h) != 1 || h[0].Source != "automation" {
			t.Fatal("missing first deployment", e)
		}
		if w := manage("DELETE", tokens+"/"+cred.Token.ID, "", ownerCookie, true); w.Code != 204 {
			t.Fatal(w.Code)
		}
		if w := deployRequest(s, "GET", appDeployPrefix+"uploads/"+requestID, cred.Secret, nil); w.Code != 401 {
			t.Fatal("revoked upload still usable", w.Code)
		}
	})
	// 凭据在中间件检查后失效时，提交事务仍必须拒绝。
	if _, err = db.Exec("UPDATE deploy_tokens SET expires_at=now()-interval '1 second' WHERE id=$1", credential.Token.ID); err != nil {
		t.Fatal(err)
	}
	latest, _ := apps.Get(ctx, app.ID, actor)
	if _, err = store.SaveAppImage(ctx, latest, grant, containerapp.ImageUpdate{Image: "example/app:v3", ExpectedGeneration: latest.Generation, RequestID: uuid.NewString()}); !errors.Is(err, deploytoken.ErrInvalid) {
		t.Fatal("expired grant raced transaction", err)
	}
	if w := deployRequest(s, "GET", appDeployPrefix+"app", plain, nil); w.Code != 401 {
		t.Fatal("expired token accepted", w.Code)
	}
	if w := manage("DELETE", path+"/"+credential.Token.ID, "", ownerCookie, true); w.Code != 204 {
		t.Fatal("revoke", w.Code)
	}
	if w := deployRequest(s, "GET", appDeployPrefix+"app", plain, nil); w.Code != 401 {
		t.Fatal("revoked token accepted", w.Code)
	}
	t.Run("selectable-image-sources", func(t *testing.T) {
		empty, err := apps.Save(ctx, "", actor, containerapp.Input{Name: "Dual", Slug: "dual", Empty: true,
			Spec: containerapp.Spec{Port: 3030, MemoryMiB: 128, CPUs: 0.5}}, 0)
		if err != nil {
			t.Fatal(err)
		}
		target := "/api/apps/" + empty.ID + "/deploy-tokens"
		if w := manage("POST", target, `{"name":"invalid","imageSource":"all"}`, ownerCookie, true); w.Code != 400 {
			t.Fatal("accepted unknown source", w.Code)
		}
		// issue 核实管理端创建、持久化和自动部署接口给出的权限一致。
		issue := func(target, source string, upload, registry bool) (*deployclient.Client, string) {
			t.Helper()
			w := manage("POST", target, `{"name":"test","imageSource":"`+source+`"}`, ownerCookie, true)
			var result struct {
				Token  deploytoken.Token
				Secret string
			}
			if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Token.ImageSource != source || result.Token.CanUploadImage != upload {
				t.Fatal("issue", source, w.Code)
			}
			client, e := deployclient.New(httpServer.URL, result.Secret)
			if e != nil {
				t.Fatal(e)
			}
			current, e := client.Application(ctx, 0)
			if e != nil || current.CanDeployImage == nil || *current.CanDeployImage != registry || current.CanUploadImage != upload {
				t.Fatal("effective permissions", source, e)
			}
			return client, result.Token.ID
		}
		both, _ := issue(target, "both", true, true)
		registry, _ := issue(target, "registry", false, true)
		archive, _ := issue(target, "archive", true, false)
		listed := manage("GET", target, "", ownerCookie, true)
		for _, source := range []string{"archive", "registry", "both"} {
			if listed.Code != 200 || !strings.Contains(listed.Body.String(), `"imageSource":"`+source+`"`) {
				t.Fatal("missing source in token list", source)
			}
		}
		if w := deployRequest(s, "POST", appDeployPrefix+"uploads", registry.Token, []byte("{}")); w.Code != 403 {
			t.Fatal("registry token allowed upload", w.Code)
		}
		if w := deployRequest(s, "POST", appDeployPrefix+"deploy", archive.Token, body); w.Code != 403 {
			t.Fatal("archive token allowed registry", w.Code)
		}
		for _, image := range []string{"example/app", "upload://" + uuid.NewString() + "/bad.tar", "https://example.org/bad:v1"} {
			if _, e := both.DeployApplication(ctx, image, 1, ""); e == nil {
				t.Fatal("invalid first reference", image)
			}
		}
		// completed 等待实际的后台队列，检查本次操作没有沿用其他来源的拉取凭据。
		completed := func(client *deployclient.Client, ack deployclient.Application, err error) containerapp.Operation {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			wait, stop := context.WithTimeout(ctx, 15*time.Second)
			defer stop()
			if _, e := client.WaitApplication(wait, ack.AppID, ack.Generation, &bytes.Buffer{}); e != nil {
				t.Fatal(e)
			}
			select {
			case op := <-runtime.operations:
				if op.ID != ack.AppID || op.Generation != ack.Generation || op.Spec.Registry != nil {
					t.Fatal("incorrect operation or inherited registry credentials")
				}
				return op
			case <-wait.Done():
				t.Fatal("operation missing")
			}
			return containerapp.Operation{}
		}
		ack, err := both.DeployApplication(ctx, "ghcr.io/example/app:v1", 1, "")
		if op := completed(both, ack, err); op.Spec.Image != "ghcr.io/example/app:v1" || op.Spec.Port != 3030 {
			t.Fatal("first image did not retain settings")
		}
		if _, err := both.DeployApplication(ctx, "other/app:v2", 2, ""); err == nil {
			t.Fatal("dual permission bypassed repository check")
		}
		file := filepath.Join(t.TempDir(), "test.tar")
		if err := os.WriteFile(file, automationArchive(t, 1024), 0600); err != nil {
			t.Fatal(err)
		}
		ack, err = both.UploadApplication(ctx, file, 2, "", nil)
		if op := completed(both, ack, err); !strings.HasPrefix(op.Spec.Image, "upload://") {
			t.Fatal("archive switch failed")
		}
		ack, err = registry.DeployApplication(ctx, "example/public:v1", 3, "")
		completed(registry, ack, err)
		// 原应用配置了私有拉取凭据。切换到镜像包后不应保留或转发它。
		local, id := issue(path, "archive", true, false)
		ack, err = local.UploadApplication(ctx, file, 4, "", nil)
		completed(local, ack, err)
		if w := manage("DELETE", path+"/"+id, "", ownerCookie, true); w.Code != 204 {
			t.Fatal(w.Code)
		}
	})
	change := auth.RoleChange{ActorID: admin.ID, SuperAdminEmail: admin.Email, TargetID: other.ID, Expected: auth.RoleUser, Role: auth.RoleAdmin}
	delegated, err := store.ChangeUserRole(ctx, change)
	if err != nil {
		t.Fatal(err)
	}
	adminToken, _, _ := deploytoken.NewApp(app.ID, "Admin CI", 30)
	if err = store.CreateAppDeployToken(ctx, adminToken, delegated); err != nil {
		t.Fatal(err)
	}
	change.Expected, change.Role = auth.RoleAdmin, auth.RoleUser
	if _, err = store.ChangeUserRole(ctx, change); err != nil {
		t.Fatal(err)
	}
	if _, err = store.AuthenticateDeployToken(ctx, adminToken.Hash); !errors.Is(err, deploytoken.ErrInvalid) {
		t.Fatal("demoted admin grant accepted", err)
	}
	if tokens, err := store.ListAppDeployTokens(ctx, app.ID, owner); err != nil || len(tokens) != 0 {
		t.Fatalf("demoted admin grant still consumes quota: %d %v", len(tokens), err)
	}
	ownerToken, _, _ := deploytoken.NewApp(app.ID, "Owner CI", 30)
	if err = store.CreateAppDeployToken(ctx, ownerToken, owner); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE container_apps SET owner_user_id=$2 WHERE id=$1", app.ID, other.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = store.AuthenticateDeployToken(ctx, ownerToken.Hash); !errors.Is(err, deploytoken.ErrInvalid) {
		t.Fatal("transferred application grant accepted", err)
	}
}
