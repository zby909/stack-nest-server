package httpserver

import (
	"archive/zip"
	"bytes"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"stacknest/server/internal/project"
)

// TestLegacyUploadWithoutIndex 旧版一次性表单无法复用归档，缺入口应给出可操作的提示。
func TestLegacyUploadWithoutIndex(t *testing.T) {
	rec := httptest.NewRecorder()
	request := createProjectRequestWithArchive(t, "Page", "page", zipWithFile(t, "home.htm", "hello"))
	newTestServer(t).http.Handler.ServeHTTP(rec, request)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "选择首页") {
		t.Fatalf("unexpected legacy response: %d %s", rec.Code, rec.Body)
	}
}

// TestServeSiteNestedIndex 验证选中的嵌套首页可直达，根首页和禁用路径仍按原规则处理。
func TestServeSiteNestedIndex(t *testing.T) {
	s := newTestServer(t)
	var archive bytes.Buffer
	w := zip.NewWriter(&archive)
	if err := w.AddFS(fstest.MapFS{
		"folder/index.html":  {Data: []byte("nested page")},
		"folder/main.css":    {Data: []byte("body{}")},
		".hidden/index.html": {Data: []byte("hidden")},
		"api/index.html":     {Data: []byte("blocked")},
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	_, err := s.projects.Create(t.Context(), project.CreateInput{
		OwnerID: "owner", Name: "Nested", Slug: "nested", FileName: "site.zip",
		Entry: "folder/index.html", Source: &archive,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path   string
		status         int
		body, location string
	}{
		{"GET", "/", 200, "/folder/index.html", ""},
		{"GET", "/folder/index.html?v=1", 200, "nested page", ""},
		{"HEAD", "/folder/index.html", 200, "", ""},
		{"GET", "/index.html", 301, "", "./"},
		{"GET", "/.hidden/index.html", 404, "", ""},
		{"GET", "/api/index.html", 404, "", ""},
		{"GET", "/missing/index.html", 404, "", ""},
		{"GET", "/folder/main.css", 200, "body{}", ""},
		{"GET", "/folder/missing.css", 404, "", ""},
	} {
		r := httptest.NewRequest(tc.method, "http://stack-nest-nested.localhost"+tc.path, nil)
		rec := httptest.NewRecorder()
		s.http.Handler.ServeHTTP(rec, r)
		if rec.Code != tc.status || rec.Header().Get("Location") != tc.location ||
			!strings.Contains(rec.Body.String(), tc.body) || (tc.method == "HEAD" && rec.Body.Len() != 0) {
			t.Errorf("%s %s: %d, location=%q, body=%q", tc.method, tc.path, rec.Code, rec.Header().Get("Location"), rec.Body)
		}
	}
}
