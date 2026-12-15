package httpserver

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"stacknest/server/internal/auth"
	"stacknest/server/internal/containerapp"
	"stacknest/server/internal/resumable"
	"stacknest/server/internal/storage"
)

type imageAppStore struct {
	containerapp.Store
	app        containerapp.App
	writes     int
	afterWrite func()
}

// App 返回当前用户自己的应用。
func (s *imageAppStore) App(ctx context.Context, id string, actor containerapp.Actor) (containerapp.App, error) {
	if err := ctx.Err(); err != nil {
		return containerapp.App{}, err
	}
	if s.app.ID != id || s.app.OwnerID != actor.ID {
		return containerapp.App{}, containerapp.ErrNotFound
	}
	return s.app, nil
}

// SaveApp 记录真实加密配置和入队次数。
func (s *imageAppStore) SaveApp(_ context.Context, a containerapp.App, _ containerapp.Actor, _ bool) error {
	a.Generation++
	a.Status = "pending"
	a.Action = "deploy"
	s.app = a
	s.writes++
	if s.afterWrite != nil {
		s.afterWrite()
		s.afterWrite = nil
	}
	return nil
}

type imageAppRuntime struct{ containerapp.Runtime }

// Health 模拟运行器在线。
func (imageAppRuntime) Health(context.Context) error { return nil }

// State 模拟尚无运行容器。
func (imageAppRuntime) State(context.Context, string, string) (containerapp.Result, error) {
	return containerapp.Result{}, containerapp.ErrNotFound
}

// TestImageUploadHTTP 经由真实路由、Cookie、摘要校验和入队，确认不可跨用户、跨目标或重复部署。
func TestImageUploadHTTP(t *testing.T) {
	s := platformServer(t, auth.RoleUser, nil)
	guard := storage.New(t.TempDir())
	guard.Read = func(string) (storage.Usage, error) {
		return storage.Usage{TotalBytes: 32 << 30, FreeBytes: 26 << 30}, nil
	}
	db := &imageAppStore{}
	s.config.Storage = guard
	s.imageUploads = resumable.NewImages(guard, containerapp.MaxImageBytes)
	s.config.Apps = containerapp.New(db, imageAppRuntime{}, "test-only-image-upload-key-long-enough", guard, nil)
	const base = "/api/app-image-uploads"
	var disconnect bool
	// call 发送真实管理端请求，检查响应码及正文。
	call := func(method, path, body string, code int) string {
		t.Helper()
		req := platformRequest(method, path, "http://localhost", true)
		req.Body = io.NopCloser(strings.NewReader(body))
		req.ContentLength = int64(len(body))
		req.Header.Set("Content-Type", "application/json")
		if method == "PATCH" {
			req.Header.Set("Content-Type", "application/octet-stream")
			req.Header.Set("Upload-Offset", "0")
		}
		w := httptest.NewRecorder()
		if disconnect {
			ctx, cancel := context.WithCancel(req.Context())
			defer cancel()
			req = req.WithContext(ctx)
			db.afterWrite = cancel
		}
		s.http.Handler.ServeHTTP(w, req)
		if w.Code != code {
			t.Fatalf("%s %s got %d want %d %s", method, path, w.Code, code, w.Body)
		}
		return w.Body.String()
	}
	w := httptest.NewRecorder()
	s.http.Handler.ServeHTTP(w, platformRequest("POST", base, "http://localhost", false))
	if w.Code != 401 {
		t.Fatal("unauthenticated upload", w.Code)
	}
	const data = "sample tar bytes for transport"
	id := uuid.NewString()
	meta := map[string]any{"id": id, "slug": "sample", "fileName": "demo.tar", "size": len(data), "sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(data)))}
	// encode 不把文件内容放进元数据请求。
	encode := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	meta["fileName"] = "path/file.tar"
	call("POST", base, encode(meta), 400)
	meta["fileName"] = "demo.tar"
	meta["size"] = containerapp.MaxImageBytes + 1
	call("POST", base, encode(meta), 400)
	meta["size"] = len(data)
	call("POST", base, encode(meta), 201)
	if _, e := s.imageUploads.Get(id, "unrelated"); e == nil {
		t.Fatal("shared across users")
	}
	path := base + "/" + id
	call("GET", path, "", 200)
	input := map[string]any{"imageUploadId": id, "name": "Demo", "slug": "sample", "image": "", "memoryMiB": 128, "cpus": 0.5, "port": 3000, "clearRegistry": true}
	call("POST", "/api/apps", encode(input), 409)
	call("PATCH", path, data, 200)
	call("PATCH", path, data, 409)
	input["slug"] = "other"
	call("POST", "/api/apps", encode(input), 409)
	input["slug"] = "sample"
	input["image"] = "docker.io/example/demo:v1"
	call("POST", "/api/apps", encode(input), 400)
	input["image"] = ""
	call("POST", "/api/apps", encode(input), 202)
	call("POST", "/api/apps", encode(input), 202)
	if db.writes != 1 {
		t.Fatalf("duplicate enqueue: %d", db.writes)
	}
	internal, ok := containerapp.ArchiveID(db.app.Image)
	if !ok || internal == id {
		t.Fatal("expected internal image reference")
	}
	call("DELETE", path, "", 204)
	if raw, e := os.ReadFile(filepath.Join(guard.Dir, "app-imports", internal+".tar")); e != nil || string(raw) != data {
		t.Fatal("staged file not retained", e)
	}
	id = uuid.NewString()
	meta["id"], meta["appId"] = id, db.app.ID
	call("POST", base, encode(meta), 201)
	call("PATCH", base+"/"+id, strings.Repeat("x", len(data)), 200)
	input["imageUploadId"], input["generation"] = id, 1
	call("POST", "/api/apps", encode(input), 409)
	call("PUT", "/api/apps/"+db.app.ID, encode(input), 422)
	// CLI 对同一文件与基线复用上传编号，校验失败后不能继续命中损坏的完整包。
	var retry struct{ Offset int64 }
	if err := json.Unmarshal([]byte(call("POST", base, encode(meta), 201)), &retry); err != nil || retry.Offset != 0 {
		t.Fatalf("corrupt package left at offset %d: %v", retry.Offset, err)
	}
	call("PATCH", base+"/"+id, data, 200)
	call("DELETE", base+"/"+id, "", 204)
	id = uuid.NewString()
	meta["id"], input["imageUploadId"] = id, id
	call("POST", base, encode(meta), 201)
	call("PATCH", base+"/"+id, data, 200)
	input["generation"] = 2
	call("PUT", "/api/apps/"+db.app.ID, encode(input), 409)
	input["generation"] = 1
	call("PUT", "/api/apps/"+db.app.ID, encode(input), 202)
	if db.writes != 2 {
		t.Fatal("update not submitted exactly once")
	}
	appPath := "/api/apps/" + db.app.ID
	call("PUT", appPath, encode(input), 202)
	db.app.Generation++
	call("PUT", appPath, encode(input), 409)
	input["generation"] = db.app.Generation - 1
	call("PUT", appPath, encode(input), 409)
	if db.writes != 2 {
		t.Fatal("stale receipt enqueued a deployment")
	}
	id = uuid.NewString()
	meta["id"], input["imageUploadId"], input["generation"] = id, id, db.app.Generation
	call("POST", base, encode(meta), 201)
	call("PATCH", base+"/"+id, data, 200)
	disconnect = true
	call("PUT", appPath, encode(input), 202)
	disconnect = false
	call("PUT", appPath, encode(input), 202)
	if db.writes != 3 {
		t.Fatal("lost receipt after disconnect")
	}
}
