package httpserver

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"stacknest/server/internal/activity"
	"stacknest/server/internal/project"
	"stacknest/server/internal/resumable"
)

// zipWithFilesForEntryTest 创建没有默认 index.html 的最小归档，供 HTTP 入口选择测试使用。
func zipWithFilesForEntryTest(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	for name, content := range files {
		file, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()
}

// entryHTTPCall 统一浏览器和部署 Token 的续传请求，确保两条入口使用相同协议。
func entryHTTPCall(s *Server, token, owner, method, path string, body []byte) *httptest.ResponseRecorder {
	if token != "" {
		return deployRequest(s, method, path, token, body)
	}
	return resumableRequest(s, method, path, body, owner, 0)
}

// createEntryUpload 上传一个待确认归档并返回同一上传编号，后续只调用 complete 选择首页。
func createEntryUpload(t *testing.T, s *Server, token, owner string, input resumable.Request, archive []byte) string {
	t.Helper()
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	prefix := "/api/uploads"
	if token != "" {
		prefix = deployPrefix + "uploads"
	}
	if response := entryHTTPCall(s, token, owner, http.MethodPost, prefix, body); response.Code != http.StatusCreated {
		t.Fatalf("create upload: %d %s", response.Code, response.Body.String())
	}
	path := prefix + "/" + input.ID
	if response := entryHTTPCall(s, token, owner, http.MethodPatch, path, archive); response.Code != http.StatusOK {
		t.Fatalf("append upload: %d %s", response.Code, response.Body.String())
	}
	return path
}

// decodeEntryRequired 校验 422 只公开结构化首页候选，不把普通错误误判为选择流程。
func decodeEntryRequired(t *testing.T, response *httptest.ResponseRecorder, want []string) {
	t.Helper()
	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("entry choice status: %d %s", response.Code, response.Body.String())
	}
	var value struct {
		Code    string   `json:"code"`
		Error   string   `json:"error"`
		Entries []string `json:"entries"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &value); err != nil {
		t.Fatal(err)
	}
	if value.Code != "entry_required" || !strings.Contains(value.Error, "index.html") || len(value.Entries) != len(want) {
		t.Fatalf("entry choice payload: %+v", value)
	}
	for _, entry := range want {
		found := false
		for _, candidate := range value.Entries {
			if candidate == entry {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("missing candidate %q in %#v", entry, value.Entries)
		}
	}
}

// TestResumableEntrySelectionHTTP 验证浏览器和部署 Token 都能在同一上传会话选择首页并幂等重试。
func TestResumableEntrySelectionHTTP(t *testing.T) {
	tests := []struct {
		name       string
		archive    map[string]string
		selected   string
		candidates []string
		makeServer func(*testing.T) (*Server, string, string, project.Project)
		makeInput  func(string, []byte, project.Project) resumable.Request
	}{
		{
			name:       "browser-multiple",
			archive:    map[string]string{"dist/home.html": "home", "dist/about.htm": "about"},
			selected:   "dist/about.htm",
			candidates: []string{"dist/home.html", "dist/about.htm"},
			makeServer: func(t *testing.T) (*Server, string, string, project.Project) {
				server := newTestServer(t)
				return server, "", "alice", project.Project{}
			},
			makeInput: func(id string, archive []byte, _ project.Project) resumable.Request {
				return resumable.Request{ID: id, Kind: "create", Name: "Entry Site", Slug: "entry-site", Preview: true, FileName: "site.zip", Size: int64(len(archive)), SHA256: sha256Hex(archive)}
			},
		},
		{
			name:       "deploy-token-single",
			archive:    map[string]string{"home.html": "home"},
			selected:   "home.html",
			candidates: []string{"home.html"},
			makeServer: func(t *testing.T) (*Server, string, string, project.Project) {
				server, _, _, plain, original := automationServer(t)
				return server, plain, "", original
			},
			makeInput: func(id string, archive []byte, original project.Project) resumable.Request {
				return resumable.Request{ID: id, Kind: "update", Slug: original.Slug, ExpectedID: project.CurrentID(original), Preview: true, FileName: "site.zip", Size: int64(len(archive)), SHA256: sha256Hex(archive)}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server, token, owner, original := test.makeServer(t)
			log, err := activity.New(server.config.Storage.Dir)
			if err != nil {
				t.Fatal(err)
			}
			server.config.Activity = log
			archive := zipWithFilesForEntryTest(t, test.archive)
			input := test.makeInput(newUUIDForEntryTest(t), archive, original)
			path := createEntryUpload(t, server, token, owner, input, archive)

			decodeEntryRequired(t, entryHTTPCall(server, token, owner, http.MethodPost, path+"/complete", nil), test.candidates)
			if events, err := log.List(); err != nil || len(events) != 0 {
				t.Fatalf("entry choice recorded as failure: %d %v", len(events), err)
			}
			status := entryHTTPCall(server, token, owner, http.MethodGet, path, nil)
			var uploadStatus struct {
				Offset    int64 `json:"offset"`
				Size      int64 `json:"size"`
				Completed bool  `json:"completed"`
			}
			if status.Code != http.StatusOK || json.Unmarshal(status.Body.Bytes(), &uploadStatus) != nil || uploadStatus.Offset != int64(len(archive)) || uploadStatus.Size != int64(len(archive)) || uploadStatus.Completed {
				t.Fatalf("upload was not left resumable: %d %s", status.Code, status.Body.String())
			}

			selectedBody := []byte(`{"entry":"` + test.selected + `"}`)
			first := entryHTTPCall(server, token, owner, http.MethodPost, path+"/complete", selectedBody)
			if first.Code != http.StatusOK {
				t.Fatalf("selected entry: %d %s", first.Code, first.Body.String())
			}
			before, err := server.projects.Get(context.Background(), input.Slug)
			if err != nil || before.Draft == nil || before.Draft.ID != "dep-"+input.ID {
				t.Fatalf("selected project: %+v %v", before, err)
			}
			if events, err := log.List(); err != nil || len(events) != 1 || events[0].Status != "succeeded" {
				t.Fatalf("successful entry activity: %+v %v", events, err)
			}

			// 收据已经完成后提交另一入口仍返回同一版本，且不会重新发布或改变项目。
			retry := entryHTTPCall(server, token, owner, http.MethodPost, path+"/complete", []byte(`{"entry":"other.html"}`))
			if retry.Code != http.StatusOK || !bytes.Equal(first.Body.Bytes(), retry.Body.Bytes()) {
				t.Fatalf("receipt retry changed response: %d %s", retry.Code, retry.Body.String())
			}
			after, err := server.projects.Get(context.Background(), input.Slug)
			if err != nil || after.Draft == nil || after.Draft.ID != before.Draft.ID || len(after.Deployments) != len(before.Deployments) {
				t.Fatalf("receipt retry changed project: before=%+v after=%+v err=%v", before, after, err)
			}
		})
	}
}

// TestResumableEntryMissingReturnsBadRequest 验证无 HTML 候选继续走原有 400 错误且记录真正失败。
func TestResumableEntryMissingReturnsBadRequest(t *testing.T) {
	tests := []struct {
		name       string
		makeServer func(*testing.T) (*Server, string, string, project.Project)
		makeInput  func(string, []byte, project.Project) resumable.Request
	}{
		{
			name: "browser",
			makeServer: func(t *testing.T) (*Server, string, string, project.Project) {
				server := newTestServer(t)
				return server, "", "alice", project.Project{}
			},
			makeInput: func(id string, archive []byte, _ project.Project) resumable.Request {
				return resumable.Request{ID: id, Kind: "create", Name: "No Entry", Slug: "no-entry", Preview: true, FileName: "site.zip", Size: int64(len(archive)), SHA256: sha256Hex(archive)}
			},
		},
		{
			name: "deploy-token",
			makeServer: func(t *testing.T) (*Server, string, string, project.Project) {
				server, _, _, plain, original := automationServer(t)
				return server, plain, "", original
			},
			makeInput: func(id string, archive []byte, original project.Project) resumable.Request {
				return resumable.Request{ID: id, Kind: "update", Slug: original.Slug, ExpectedID: project.CurrentID(original), Preview: true, FileName: "site.zip", Size: int64(len(archive)), SHA256: sha256Hex(archive)}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server, token, owner, original := test.makeServer(t)
			log, err := activity.New(server.config.Storage.Dir)
			if err != nil {
				t.Fatal(err)
			}
			server.config.Activity = log
			archive := zipWithFilesForEntryTest(t, map[string]string{"readme.txt": "no HTML entry"})
			input := test.makeInput(newUUIDForEntryTest(t), archive, original)
			path := createEntryUpload(t, server, token, owner, input, archive)
			response := entryHTTPCall(server, token, owner, http.MethodPost, path+"/complete", nil)
			if response.Code != http.StatusBadRequest || strings.Contains(response.Body.String(), "entry_required") || strings.Contains(response.Body.String(), "entries") {
				t.Fatalf("missing entry status: %d %s", response.Code, response.Body.String())
			}
			events, err := log.List()
			if err != nil || len(events) != 1 || events[0].Status != "failed" {
				t.Fatalf("missing-entry activity: %+v %v", events, err)
			}
		})
	}
}

// sha256Hex 返回续传元数据所需的小写摘要。
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// newUUIDForEntryTest 生成测试上传编号，避免手写编号影响收据边界测试。
func newUUIDForEntryTest(t *testing.T) string {
	t.Helper()
	return uuid.NewString()
}
