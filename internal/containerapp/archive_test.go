package containerapp

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"stacknest/server/internal/storage"
)

type archiveRuntime struct {
	testRuntime
	op Operation
}

type offlineArchiveRuntime struct{ testRuntime }

// Health 模拟运行器暂时离线。
func (*offlineArchiveRuntime) Health(context.Context) error { return ErrUnavailable }

// TestArchiveLifecycleWithoutContainer 首次未成功部署的包不能直接启动，空应用不依赖运行器即可删除。
func TestArchiveLifecycleWithoutContainer(t *testing.T) {
	ctx := context.Background()
	id, secret := uuid.NewString(), "archive-test-secret"
	spec := testSpec()
	spec.Registry = nil
	spec.Image = "upload://" + uuid.NewString() + "/first.tar"
	sealed, err := seal(secret, id, spec)
	if err != nil {
		t.Fatal(err)
	}
	actor := Actor{ID: "owner"}
	db := &testStore{value: App{ID: id, OwnerID: actor.ID, Slug: "demo", Generation: 2, Status: "error", Sealed: sealed}}
	service := New(db, &testRuntime{}, secret, storage.New(t.TempDir()), nil)
	for _, action := range []string{"start", "restart"} {
		if _, err := service.Queue(ctx, id, actor, action, 2); !errors.Is(err, ErrInvalid) {
			t.Errorf("unavailable image %s: %v", action, err)
		}
	}
	offline := New(db, &offlineArchiveRuntime{}, secret, storage.New(t.TempDir()), nil)
	if _, err := offline.Queue(ctx, id, actor, "delete", 2); !errors.Is(err, ErrUnavailable) {
		t.Errorf("nonempty deletion should still require a runner: %v", err)
	}
	spec.Image = ""
	db.value.Sealed, err = seal(secret, id, spec)
	if err != nil {
		t.Fatal(err)
	}
	db.value.Status = "empty"
	if _, err := offline.Queue(ctx, id, actor, "delete", 2); err != nil {
		t.Errorf("empty deletion should not require a runner: %v", err)
	}
}

// Operate 模拟新包校验失败，未替换旧容器。
func (r *archiveRuntime) Operate(_ context.Context, op Operation) (Result, error) {
	r.op = op
	return Result{}, errors.New("bad archive")
}

// TestArchivePinsAndRollback 新包不能误用旧镜像；失败后恢复原配置并释放暂存包。
func TestArchivePinsAndRollback(t *testing.T) {
	ctx := context.Background()
	root, secret, id := t.TempDir(), "archive-test-secret", uuid.NewString()
	old := testSpec()
	old.Image = "upload://" + uuid.NewString() + "/old.tar"
	old.Registry = nil
	active, e := seal(secret, id, old)
	if e != nil {
		t.Fatal(e)
	}
	original := App{ID: id, OwnerID: "owner", Slug: "local", Name: "local", Status: "ready", Generation: 3, ContainerID: "old", ImageID: "sha256:" + strings.Repeat("a", 64), Sealed: active, ActiveSealed: active}
	db, runtime := &testStore{value: original}, &archiveRuntime{}
	guard := storage.New(root)
	guard.Read = func(string) (storage.Usage, error) {
		return storage.Usage{TotalBytes: 32 << 30, FreeBytes: 20 << 30}, nil
	}
	service := New(db, runtime, secret, guard, nil)
	actor := Actor{ID: "owner"}
	input := Input{Name: "local", Slug: "local", Spec: old}
	input.Image = "upload://" + uuid.NewString() + "/another.tar"
	if _, err := service.Save(ctx, id, actor, input, 3); err == nil {
		t.Fatal("foreign reference accepted")
	}
	input.Image = old.Image
	if _, err := service.Save(ctx, id, actor, input, 3); err != nil {
		t.Fatal(err)
	}
	db.value.Action = "deploy"
	service.execute(ctx, db.value)
	if runtime.op.ImageID != original.ImageID {
		t.Fatal("config-only update discarded image")
	}
	db.value = original
	input.Image = ""
	f, err := os.CreateTemp(root, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err = f.WriteString("fake tar"); err != nil {
		t.Fatal(err)
	}
	app, err := service.SaveArchive(ctx, id, actor, input, 3, "new.tar", f)
	if err != nil {
		t.Fatal(err)
	}
	imageID, ok := ArchiveID(app.Image)
	if !ok {
		t.Fatal(app.Image)
	}
	path := filepath.Join(root, "app-imports", imageID+".tar")
	if _, err = os.Stat(path); err != nil {
		t.Fatal(err)
	}
	db.value.Status, db.value.Action = "pending", "deploy"
	stale := time.Now().Add(-25 * time.Hour)
	if err = os.Chtimes(path, stale, stale); err != nil {
		t.Fatal(err)
	}
	service.CleanStagedImages(ctx)
	if _, err = os.Stat(path); err != nil {
		t.Fatal("cleanup touched queued archive", err)
	}
	service.execute(ctx, db.value)
	if runtime.op.ImageID != "" || runtime.op.Spec.Image != app.Image || db.completed.Sealed != active || db.result.ImageID != original.ImageID || db.result.ContainerID != original.ContainerID {
		t.Fatal("failed to restore original configuration and image")
	}
	if _, err = os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("import file not released", err)
	}
}
