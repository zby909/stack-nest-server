package dockerrunner

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"stacknest/server/internal/containerapp"
	"stacknest/server/internal/storage"
	"strings"
	"testing"
)

// TestRollbackPinnedImage 遗失、内容不符或挂载不兼容时失败，不能重新拉取历史标签。
func TestRollbackPinnedImage(t *testing.T) {
	id := "sha256:" + strings.Repeat("a", 64)
	for _, c := range []struct {
		code           int
		actual, volume string
		ok             bool
	}{
		{200, id, "/data", true}, {404, id, "/data", false}, {200, "other", "/data", false}, {200, id, "/other", false},
	} {
		r := &Runner{}
		calls := 0
		r.engine = &Engine{client: &http.Client{Transport: pullTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			if req.Method != "GET" || !strings.HasSuffix(req.URL.Path, "/images/"+id+"/json") {
				t.Errorf("unexpected request %s", req.URL.Path)
			}
			body := `{"Id":"` + c.actual + `","Os":"linux","Architecture":"amd64","Size":512,"Config":{"Volumes":{"` + c.volume + `":{}}}}`
			return &http.Response{StatusCode: c.code, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}}
		_, err := r.deploymentImage(t.Context(), containerapp.Operation{Action: "deploy", RollbackImageID: id, Spec: containerapp.Spec{Image: "example/app:latest", DataPath: "/data"}})
		if (err == nil) != c.ok || calls != 1 {
			t.Fatalf("case %+v calls=%d err=%v", c, calls, err)
		}
	}
}

// TestVolumeIsolation 调整顺序不改变卷归属，旧主目录不变。
func TestVolumeIsolation(t *testing.T) {
	id := "11111111-1111-4111-8111-111111111111"
	r := &Runner{dataDir: t.TempDir(), source: "root"}
	s := containerapp.Spec{DataPath: "/old", ExtraDataPaths: []string{"/db", "/logs"}}
	first, err := r.bind(id, s)
	if err != nil {
		t.Fatal(err)
	}
	slices.Reverse(s.ExtraDataPaths)
	next, err := r.bind(id, s)
	if err != nil || first[0]["Source"] != filepath.Join("root", "apps", id, "data") || first[1]["Source"] == first[2]["Source"] || first[1]["Source"] != next[2]["Source"] {
		t.Fatal(first, next, err)
	}
	v := imageInfo{Os: "linux", Architecture: "amd64", Config: imageConfig{ExposedPorts: map[string]any{"80/tcp": nil, "9090/tcp": nil, "53/udp": nil}, Volumes: map[string]any{"/db": nil, "/logs": nil}}}
	if !slices.Equal(v.metadata().Ports, []int{80, 9090}) || r.validateImage(v, s) != nil {
		t.Fatal("metadata")
	}
	s.ExtraDataPaths = nil
	if r.validateImage(v, s) == nil {
		t.Fatal("anonymous volumes")
	}
}

// TestInspectRegistry 验证预检单独拉取、不启动任何容器、不回传镜像秘密。
func TestInspectRegistry(t *testing.T) {
	guard := storage.New(t.TempDir())
	guard.Read = func(string) (storage.Usage, error) {
		return storage.Usage{TotalBytes: 40 << 30, FreeBytes: 30 << 30}, nil
	}
	runner := &Runner{dataDir: t.TempDir(), guard: guard}
	pulls := 0
	runner.engine = &Engine{client: &http.Client{Transport: pullTransport(func(r *http.Request) (*http.Response, error) {
		body := "[]"
		switch {
		case strings.HasSuffix(r.URL.Path, "/images/json"):
		case strings.HasSuffix(r.URL.Path, "/images/create") && r.Method == "POST":
			pulls++
			body = `{"status":"complete"}`
		case strings.HasSuffix(r.URL.Path, "/example/web:v1/json") && r.Method == "GET":
			body = `{"Os":"linux","Architecture":"amd64","Config":{"Env":["SECRET=never-show"],"Volumes":{"/data":{}},"ExposedPorts":{"3000/tcp":{}}}}`
		default:
			t.Errorf("unexpected Docker operation %s", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}}
	// inspect 模拟 API 通过私有通道发起的请求。
	inspect := func(payload string) *httptest.ResponseRecorder {
		out := httptest.NewRecorder()
		runner.handleInspectImage(out, httptest.NewRequest("POST", "/images/inspect", strings.NewReader(payload)))
		return out
	}
	if out := inspect(`{"image":"upload://11111111-1111-4111-8111-111111111111/photo.tar"}`); out.Code != 400 || pulls != 0 {
		t.Fatal("local archive accepted")
	}
	out := inspect(`{"image":"example/web:v1"}`)
	text := out.Body.String()
	if out.Code != 200 || pulls != 1 || strings.Contains(text, "never-show") || !strings.Contains(text, "/data") || !strings.Contains(text, "3000") {
		t.Fatal("invalid registry check", out.Code, text)
	}
}
