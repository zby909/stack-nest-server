package containerapp

import (
	"stacknest/server/internal/storage"
	"strings"
	"testing"
)

// TestRollbackConfiguration 只切换镜像，当前密钥随应用保留，仓库密码不得跨仓库复用。
func TestRollbackConfiguration(t *testing.T) {
	const secret, id = "thirty-two-byte-test-secret-only", "0c2d84bb-15a1-492b-938a-83282600c112"
	spec := testSpec()
	spec.Registry = &Registry{Username: "test", Password: "registry-only-test"}
	active, err := seal(secret, id, spec)
	if err != nil {
		t.Fatal(err)
	}
	for _, image := range []string{"docker.io/example/app:v0", "docker.io/example/other:v1", "upload://7b453d99-18d3-4b77-92fe-d21abfeb9fcb/app.tar"} {
		app := App{ID: id, Generation: 8, ImageID: "sha256:" + strings.Repeat("a", 64), Status: "stopped", Sealed: active, ActiveSealed: active}
		target := &RollbackTarget{Generation: 3, Image: image, ImageID: "sha256:" + strings.Repeat("b", 64)}
		store := &testStore{value: app, previous: target}
		svc := New(store, &testRuntime{fail: true}, secret, storage.New(t.TempDir()), nil)
		next, err := svc.Rollback(t.Context(), id, Actor{}, 8, 3)
		if err != nil {
			t.Fatal(err)
		}
		got, err := open(secret, id, next.Sealed)
		if err != nil || got.Image != image || got.Env["SECRET"] != spec.Env["SECRET"] || got.Port != spec.Port || got.DataPath != spec.DataPath || (got.Registry != nil) != (image == "docker.io/example/app:v0") || next.ImageID != app.ImageID || next.RollbackImageID != target.ImageID {
			t.Fatal("incorrect rollback config", err)
		}
		next.Action = "deploy"
		svc.execute(t.Context(), next)
		if store.completed.Sealed != active || store.message == "" {
			t.Fatal("failed rollback replaced active configuration")
		}
	}
}
