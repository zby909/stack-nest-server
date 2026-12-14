package containerapp

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

type imageRuntimeFixture struct {
	testRuntime
	request   ImageRequest
	deleted   int
	inventory ImageInventory
}

// Images 记录服务层传给运行器的保护引用。
func (r *imageRuntimeFixture) Images(_ context.Context, request ImageRequest) (ImageInventory, error) {
	r.request = request
	return r.inventory, nil
}

// DeleteImage 只记录真正通过服务层互斥与状态检查的删除。
func (r *imageRuntimeFixture) DeleteImage(_ context.Context, request ImageRequest) error {
	r.request = request
	r.deleted++
	return nil
}

type retentionStore struct {
	testStore
	other   App
	history map[string][]Deployment
}

// Apps 提供一个刚完成的应用及另一个共享旧镜像的应用。
func (s *retentionStore) Apps(context.Context, Actor) ([]App, error) {
	return []App{s.value, s.other}, nil
}

// AppImageHistory 提供已去重的成功部署，按最近使用倒序。
func (s *retentionStore) AppImageHistory(context.Context) (map[string][]Deployment, error) {
	return s.history, nil
}

// TestRetireImages 限定成功代次，排除跨应用保留、来源未知、使用中及并发任务。
func TestRetireImages(t *testing.T) {
	ctx := context.Background()
	items := []Deployment{}
	runtime := &imageRuntimeFixture{}
	for i, char := range []string{"a", "b", "c", "d", "e", "f", "0"} {
		id := "sha256:" + strings.Repeat(char, 64)
		items = append(items, Deployment{Generation: int64(7 - i), ImageID: id, Image: "example/app:" + char})
		runtime.inventory.Images = append(runtime.inventory.Images, ImageUsage{ID: id, Managed: i != 4, Removable: i != 5})
	}
	store := &retentionStore{
		testStore: testStore{value: App{ID: "one", ImageID: items[0].ImageID, Status: "ready", Generation: 7}},
		other:     App{ID: "two", ImageID: items[6].ImageID, Status: "stopped"},
		history:   map[string][]Deployment{"one": items, "two": {items[6], items[2]}},
	}
	service := New(store, runtime, "", nil, nil)
	completed := map[string]int64{"one": 7}
	service.retireImages(ctx, map[string]int64{"one": 6})
	store.other.Status = "pending"
	service.retireImages(ctx, completed)
	store.other.Status = "stopped"
	service.imageMu.RLock()
	service.retireImages(ctx, completed)
	service.imageMu.RUnlock()
	if runtime.deleted != 0 {
		t.Fatal("unexpected deletion during conflict")
	}
	service.retireImages(ctx, completed)
	if runtime.deleted != 1 || runtime.request.ID != items[3].ImageID || runtime.request.ExpectedReference != items[3].Image {
		t.Fatal("wrong image selected", runtime.request, runtime.deleted)
	}
	if _, err := service.Images(ctx); err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{0, 1, 2, 6} {
		if !slices.Contains(runtime.request.Protected, items[i].ImageID) {
			t.Fatal("unprotected image", i)
		}
	}
}

// TestImageReferencesAndQueueLock 保护停止应用、恢复配置和排队任务，拒绝沿用旧清单。
func TestImageReferencesAndQueueLock(t *testing.T) {
	ctx := context.Background()
	const secret = "image-cleanup-test-secret"
	const id = "0c2d84bb-15a1-492b-938a-83282600c112"
	spec := testSpec()
	sealed, err := seal(secret, id, spec)
	if err != nil {
		t.Fatal(err)
	}
	spec.Image = "docker.io/example/app:previous"
	previous, err := seal(secret, id, spec)
	if err != nil {
		t.Fatal(err)
	}
	imageID := "sha256:" + strings.Repeat("a", 64)
	store := &testStore{value: App{ID: id, Status: "stopped", ImageID: imageID, Sealed: sealed, ActiveSealed: previous}}
	runtime := &imageRuntimeFixture{}
	service := New(store, runtime, secret, nil, nil)
	if _, err := service.Images(ctx); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{imageID, testSpec().Image, spec.Image} {
		if !slices.Contains(runtime.request.Protected, ref) {
			t.Fatal("missing protected reference", ref)
		}
	}
	for _, status := range []string{"pending", "deploying"} {
		store.value.Status = status
		if err := service.DeleteImage(ctx, imageID); !errors.Is(err, ErrBusy) {
			t.Fatal(status, err)
		}
	}
	store.value.Status = "stopped"
	service.imageMu.RLock()
	err = service.DeleteImage(ctx, imageID)
	service.imageMu.RUnlock()
	if !errors.Is(err, ErrBusy) {
		t.Fatal("enqueue lock bypassed", err)
	}
	store.value.Sealed = "corrupt"
	if err := service.DeleteImage(ctx, imageID); err == nil {
		t.Fatal("corrupt config allowed deletion")
	}
	store.value.Sealed = sealed
	if err := service.DeleteImage(ctx, "example/app:latest"); err == nil {
		t.Fatal("mutable reference allowed")
	}
	if runtime.deleted != 0 {
		t.Fatal("unsafe deletion reached runner")
	}
	if err := service.DeleteImage(ctx, imageID); err != nil {
		t.Fatal(err)
	}
	if runtime.deleted != 1 || runtime.request.ID != imageID {
		t.Fatal("safe request not forwarded")
	}
}
