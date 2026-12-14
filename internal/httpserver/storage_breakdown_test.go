package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"stacknest/server/internal/auth"
	"stacknest/server/internal/project"
)

type storageProjects struct{ ProjectService }

// List 返回包含两个正式版和一个预览的站点以及一个空项目。
func (storageProjects) List(_ context.Context, actor project.Actor) ([]project.Summary, error) {
	if !actor.IsAdmin {
		return nil, errors.New("admin required")
	}
	return []project.Summary{{Usage: map[string]project.PublishedFiles{"current": {Bytes: 10}, "previous": {Bytes: 20}, "preview": {Bytes: 5}}}, {}}, nil
}

// TestStorageBreakdown 验证按需汇总、局部不可用、并发保护与临时文件统计。
func TestStorageBreakdown(t *testing.T) {
	server := platformServer(t, auth.RoleSuperAdmin, nil)
	server.projects = storageProjects{}
	// 模拟数据库失败，不向浏览器返回底层路径。
	server.config.DatabaseSize = func(context.Context) (int64, error) { return 0, errors.New("private-path") }
	for _, dir := range []string{"not-a-ticket", "080ecc09-33de-446f-b8ec-88f3949247d4"} {
		path := filepath.Join(server.config.Storage.Dir, "uploads", dir)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "archive"), []byte("abc"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	r := platformRequest("GET", "/api/system/storage", "http://localhost", true)
	res := httptest.NewRecorder()
	server.http.Handler.ServeHTTP(res, r)
	var report storageBreakdown
	if err := json.Unmarshal(res.Body.Bytes(), &report); err != nil || res.Code != 200 || report.Sites == nil || *report.Sites != (siteSpace{Bytes: 35, Count: 2, Versions: 3}) ||
		report.Images != nil || report.DatabaseBytes != nil || report.Backups != nil || report.UploadBytes == nil || *report.UploadBytes != 3 || report.CheckedAt.IsZero() || strings.Contains(res.Body.String(), "private-path") {
		t.Fatal(res.Code, res.Body.String(), err)
	}
	if summarizeSites([]project.Summary{{UsageErr: project.ErrUsageUnavailable}}) != nil {
		t.Fatal("partial usage must not count as zero")
	}
	server.storageMu.Lock()
	defer server.storageMu.Unlock()
	res = httptest.NewRecorder()
	server.http.Handler.ServeHTTP(res, r)
	if res.Code != 409 {
		t.Fatal(res.Code)
	}
}
