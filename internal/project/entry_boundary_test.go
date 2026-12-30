package project_test

import (
	"archive/zip"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"

	"stacknest/server/internal/project"
)

// TestCreatePreviewEntryRetry 验证等待选首页时不留暂停标记或项目，同名重试可创建草稿。
func TestCreatePreviewEntryRetry(t *testing.T) {
	s, _, _, root := setupProject(t)
	var archive bytes.Buffer
	w := zip.NewWriter(&archive)
	if err := w.AddFS(fstest.MapFS{"start.html": {Data: []byte("chosen")}}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	input := project.CreateInput{
		OwnerID: "owner", Name: "Pick", Slug: "pick", Preview: true,
		FileName: "site.zip", Source: bytes.NewReader(archive.Bytes()),
	}
	marker := filepath.Join(root, "paused", input.Slug)
	_, err := s.Create(t.Context(), input)
	var required *project.EntryRequiredError
	if !errors.As(err, &required) || len(required.Entries) != 1 || required.Entries[0] != "start.html" {
		t.Fatalf("expected entry choice, got %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected pause marker: %v", err)
	}
	if _, err := s.Get(t.Context(), input.Slug); !errors.Is(err, project.ErrNotFound) {
		t.Fatalf("unexpected project: %v", err)
	}

	input.Entry, input.Source = required.Entries[0], bytes.NewReader(archive.Bytes())
	created, err := s.Create(t.Context(), input)
	if err != nil || created.Project.Draft == nil || created.Project.Status != "draft" {
		t.Fatalf("retry failed: %+v, %v", created.Project, err)
	}
	if info, err := os.Stat(marker); err != nil || !info.IsDir() {
		t.Fatalf("missing pause marker: %v", err)
	}
	previewContent(t, s, created.Project.Draft.ID, "chosen")
}

// TestCreatePreviewPauseFailure 验证暂停失败时清理新草稿，保留原有的访问限制。
func TestCreatePreviewPauseFailure(t *testing.T) {
	s, _, _, root := setupProject(t)
	input := projectInput(t)
	input.Slug, input.Preview = "blocked", true
	marker := filepath.Join(root, "paused", input.Slug)
	if err := os.WriteFile(marker, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(t.Context(), input); err == nil {
		t.Fatal("expected pause failure")
	}
	if _, err := s.Get(t.Context(), input.Slug); !errors.Is(err, project.ErrNotFound) {
		t.Fatalf("unexpected project: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(root, "drafts", input.Slug))
	if len(entries) != 0 || (err != nil && !errors.Is(err, os.ErrNotExist)) {
		t.Fatalf("draft cleanup: %v, %v", entries, err)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "keep" {
		t.Fatalf("changed pause marker: %q, %v", data, err)
	}
}
