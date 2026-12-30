package deployclient

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"stacknest/server/internal/resumable"
	"stacknest/server/internal/storage"
)

// TestUploadEntryRetry 验证选首页前后复用原收据，只传一次文件，完成后不能再换首页。
func TestUploadEntryRetry(t *testing.T) {
	const token = "fixture-entry-token"
	const old = "dep-95d8840a-27a1-42c9-a3a2-7686e9770874"
	const chosen = "dist/子目录/主页 #1.htm"
	t.Chdir(t.TempDir())
	t.Setenv("STACKNEST_DEPLOY_TOKEN", token)
	if err := os.WriteFile("site.zip", []byte("archive"), 0600); err != nil {
		t.Fatal(err)
	}
	p := Project{ID: "project", Slug: "demo", Draft: &Version{ID: old}, Deployments: []Version{{ID: "dep-base"}}}
	var mu sync.Mutex
	var upload resumable.Request
	var status Status
	patches, completions := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("missing authorization")
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		enc := json.NewEncoder(w)
		switch r.Method + " " + r.URL.Path {
		case "GET " + apiPrefix + "project":
			enc.Encode(p)
		case "POST " + apiPrefix + "uploads":
			var req resumable.Request
			if json.Unmarshal(body, &req) != nil || req.ID == "" || req.Notes != "说明" || req.ReplaceDraftID != old ||
				req.ExpectedID != "dep-base" || !req.Preview || bytes.Contains(body, []byte(`"entry"`)) {
				t.Error("invalid upload metadata")
			}
			if upload.ID == "" {
				upload = req
				status = Status{ID: req.ID, Size: req.Size, ChunkSize: resumable.ChunkSize}
			} else if req != upload {
				t.Error("retry changed upload identity")
			}
			enc.Encode(status)
		case "PATCH " + apiPrefix + "uploads/" + upload.ID:
			patches++
			if string(body) != "archive" || status.Offset != 0 {
				t.Error("unexpected upload bytes")
			}
			status.Offset = int64(len(body))
			enc.Encode(status)
		case "POST " + apiPrefix + "uploads/" + upload.ID + "/complete":
			completions++
			if r.Header.Get("Content-Type") != "application/json" || status.Offset != status.Size {
				t.Error("invalid completion")
			}
			if completions == 1 {
				if string(body) != "{}" {
					t.Error("expected empty completion")
				}
				w.Header().Set("X-Request-ID", token)
				w.WriteHeader(http.StatusUnprocessableEntity)
				enc.Encode(map[string]any{
					"code": "entry_required", "error": token + "\n\x1b[31m",
					"entries": []string{"dist/首页.html", chosen, token + ".html", "a\n\x1b[2J\u202e.htm"},
				})
				return
			}
			if status.Completed {
				if string(body) != "{}" {
					t.Error("completed upload accepted a new entry")
				}
				enc.Encode(p)
				return
			}
			if string(body) != `{"entry":"dist/子目录/主页 #1.htm"}` {
				t.Error("unexpected entry selection")
			}
			status.Completed = true
			p.Draft = &Version{ID: "dep-" + upload.ID, PreviewURL: "https://preview.example/"}
			enc.Encode(p)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	args := []string{"upload", "--url", server.URL, "--file", "site.zip", "--notes", "说明", "--replace-draft", old}
	var out, stderr bytes.Buffer
	if Main(t.Context(), args, &out, &stderr) == 0 || out.Len() != 0 {
		t.Fatal("entry selection did not stop upload")
	}
	msg := stderr.String()
	for _, want := range []string{"--entry", "dist/首页.html", chosen} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing prompt: %s", want)
		}
	}
	if strings.Contains(msg, token) || strings.ContainsAny(msg, "\x1b\r\u202e") || strings.Contains(msg, "a\n") {
		t.Fatal("unsafe entry prompt")
	}
	states, err := filepath.Glob(".stacknest-upload-*.json")
	if err != nil || len(states) != 1 {
		t.Fatal("missing receipt", err)
	}
	before, err := os.ReadFile(states[0])
	if err != nil || bytes.Contains(before, []byte(token)) {
		t.Fatal("unsafe receipt", err)
	}
	stderr.Reset()
	changed := []string{"upload", "--url", server.URL, "--file", "site.zip", "--state", states[0], "--replace-draft", old, "--entry", chosen}
	if Main(t.Context(), changed, &out, &stderr) == 0 || !strings.Contains(stderr.String(), "续传状态") {
		t.Fatal("receipt accepted changed notes")
	}
	stderr.Reset()
	var result Result
	if Main(t.Context(), append(args, "--entry", chosen), &out, &stderr) != 0 || json.Unmarshal(out.Bytes(), &result) != nil ||
		result.Status != "preview" || result.ExpectedID != "dep-base" {
		t.Fatalf("failed to resume the original preview: %q", stderr.String())
	}
	after, err := os.ReadFile(states[0])
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("receipt changed", err)
	}
	out.Reset()
	stderr.Reset()
	if Main(t.Context(), append(args, "--entry", "dist/首页.html"), &out, &stderr) == 0 || out.Len() != 0 || !strings.Contains(stderr.String(), "已完成") {
		t.Fatal("completed upload accepted a new entry")
	}
	stderr.Reset()
	var again Result
	if Main(t.Context(), args, &out, &stderr) != 0 || json.Unmarshal(out.Bytes(), &again) != nil || again != result {
		t.Fatal("original receipt failed to return the existing preview")
	}
	mu.Lock()
	defer mu.Unlock()
	if result.DraftID != "dep-"+upload.ID || patches != 1 || completions != 3 {
		t.Fatalf("draft=%q patches=%d completions=%d", result.DraftID, patches, completions)
	}
}

// TestEntryPromptScope 普通校验失败不提示选页，也不把错误内的控制字符写入终端。
func TestEntryPromptScope(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		io.WriteString(w, `{"code":"checksum","error":"校验失败\n\u001b[31m","entries":["private.htm"]}`)
	}))
	defer server.Close()
	c, err := New(server.URL, "fixture-token")
	if err != nil {
		t.Fatal(err)
	}
	err = c.request(context.Background(), "POST", "uploads/id/complete", []byte("{}"), nil, nil)
	if err == nil || !strings.Contains(err.Error(), "校验失败") || strings.ContainsAny(err.Error(), "\n\x1b") || strings.Contains(err.Error(), "private.htm") {
		t.Fatalf("unexpected failure message: %q", err)
	}
}

// TestEntryPromptLimits 验证 UTF-8 字节边界、候选数、路径格式和终端转义。
func TestEntryPromptLimits(t *testing.T) {
	c, err := New("http://localhost", "fixture-token")
	if err != nil {
		t.Fatal(err)
	}
	edge := strings.Repeat("中", 340) + ".HTM"
	if len(edge) != 1024 || !validEntryPath(edge) || validEntryPath("a"+edge) {
		t.Fatal("invalid UTF-8 path limit")
	}
	for _, name := range []string{
		"../a.htm", "/a.htm", "./a.htm", "a//b.htm", `a\b.htm`, "a.txt", ".hidden.htm",
		"dir/.private/a.html", "__MACOSX/a.htm", "a\nb.html", "a\x1b[31m.htm",
	} {
		if validEntryPath(name) {
			t.Errorf("invalid entry accepted: %q", name)
		}
	}
	entries := make([]string, storage.MaxFiles)
	for i := range entries {
		entries[i] = "page.htm"
	}
	entries[len(entries)-1] = edge
	data, _ := json.Marshal(entries)
	if !strings.Contains(c.entryPrompt(data), edge) {
		t.Fatal("last valid candidate missing")
	}
	data, _ = json.Marshal(append(entries, "excess.htm"))
	if strings.Contains(c.entryPrompt(data), "--entry") {
		t.Fatal("oversized candidate list accepted")
	}
	data, _ = json.Marshal([]string{"a\u202e.htm", "fixture-token.htm", "x" + edge})
	msg := c.entryPrompt(data)
	if strings.Contains(msg, "fixture-token") || strings.ContainsRune(msg, '\u202e') || strings.Contains(msg, edge) {
		t.Fatal("unsafe entry prompt")
	}
}

// TestEntryResponseBound 保持完成接口的响应大小限制，不显示截断的候选列表。
func TestEntryResponseBound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		io.WriteString(w, `{"code":"entry_required","entries":["home.html"]}`+strings.Repeat(" ", 1<<20))
	}))
	defer server.Close()
	c, err := New(server.URL, "fixture-token")
	if err != nil {
		t.Fatal(err)
	}
	err = c.request(t.Context(), "POST", "uploads/id/complete", []byte("{}"), nil, nil)
	if err == nil || !strings.Contains(err.Error(), "响应过大") || strings.Contains(err.Error(), "home.html") {
		t.Fatalf("unbounded entry response: %q", err)
	}
}
