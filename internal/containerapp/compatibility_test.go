package containerapp

import (
	"context"
	"encoding/json"
	"slices"
	"stacknest/server/internal/storage"
	"strings"
	"testing"
)

// TestCompatibility 验证多目录边界、命令保密与旧客户端更新。
func TestCompatibility(t *testing.T) {
	s := testSpec()
	for _, dirs := range [][]string{{"/app"}, {"/app/data/child"}, {"/etc/x"}, {"x"}, {"/x", "/x"}, {"/1", "/2", "/3", "/4", "/5", "/6", "/7", "/8"}} {
		s.ExtraDataPaths = dirs
		if s.Validate() == nil {
			t.Fatal("unsafe mounts", dirs)
		}
	}
	s.ExtraDataPaths = []string{"/files", "/logs"}
	s.Cmd = []string{"--key=private-value"}
	s.Entrypoint = []string{"/app/start"}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(RedactLog("private-value /app/start", s), "private-value") {
		t.Fatal("log")
	}
	store := &testStore{}
	service := New(store, &testRuntime{}, "test-only-secret-with-at-least-thirty-two-bytes", storage.New(t.TempDir()), nil)
	actor := Actor{ID: "test"}
	input := Input{Name: "foo", Slug: "foo", Spec: s}
	ctx := context.Background()
	value, err := service.Save(ctx, "", actor, input, 0)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(value)
	if !value.HasCmd || !value.HasEntrypoint || strings.Contains(string(data), "private-value") {
		t.Fatal("view")
	}
	input.Spec = testSpec()
	value, err = service.Save(ctx, value.ID, actor, input, value.Generation)
	if err != nil || !value.HasCmd || !value.HasEntrypoint || !slices.Equal(value.ExtraDataPaths, s.ExtraDataPaths) {
		t.Fatal("preserve", err)
	}
	input.Cmd = []string{}
	input.Entrypoint = []string{}
	input.ExtraDataPaths = []string{}
	value, err = service.Save(ctx, value.ID, actor, input, value.Generation)
	if err != nil || value.HasCmd || value.HasEntrypoint || len(value.ExtraDataPaths) > 0 {
		t.Fatal("clear", err)
	}
}

// TestSingleCaps 验证旧默认值与单应用上限。
func TestSingleCaps(t *testing.T) {
	l := DefaultLimits()
	if l.CheckContainer(1025, 1) == nil || l.CheckContainer(64, 1.1) == nil {
		t.Fatal("default")
	}
	l.MaxCPUs = 2
	l.MaxMemoryMiB = 2048
	if l.Validate() != nil || l.CheckContainer(2048, 2) != nil {
		t.Fatal("custom")
	}
	l.MaxCPUs = 16.1
	if l.Validate() == nil {
		t.Fatal("hard cap")
	}
}
