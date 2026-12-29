package deployclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const targetWithConfig = `{"appId":"app-fixture","slug":"demo","generation":7,"status":"empty","canConfigure":true,"canUploadImage":true,"canDeployImage":true,"port":8080,"dataPath":"/data","extraDataPaths":["/db"]}`

// writePatchFile 使用独立私有文件，路径和内容都不能出现在终端输出。
func writePatchFile(t *testing.T, raw string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "private-sentinel.json")
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestPatchPreflight 按计划使用的端口和挂载目录检查，未授权或无效补丁在上传前阻断。
func TestPatchPreflight(t *testing.T) {
	parts, _ := checkImageParts(t, false, "amd64", `{"Volumes":{"/db":{},"/new":{}},"ExposedPorts":{"9090/tcp":{}}}`)
	file := writeCheckFile(t, checkTarBytes(t, parts...))
	path := writePatchFile(t, `{"port":9090,"dataPath":"/new","cmd":["raw-secret"],"envPatch":{"PASSWORD":"private-sentinel"}}`)
	report := runCheckCLI(t, 200, targetWithConfig, "generation=7", 0, "--file", file, "--config-file", path, "--expected-generation", "7")
	if report.Port != 9090 || len(report.Warnings) != 0 {
		t.Fatal("did not use effective port and volumes")
	}
	for _, tc := range []struct{ target, path, code string }{
		{checkTarget, path, "permission"},
		{targetWithConfig, path + ".missing", "config_patch"},
		{targetWithConfig, writePatchFile(t, `{"env":{"KEY":"raw-secret"}}`), "config_patch"},
		{targetWithConfig, writePatchFile(t, `{"dataPath":"/db/sub"}`), "config_patch"},
		{targetWithConfig, writePatchFile(t, `{"extraDataPaths":[]}`), "volumes"},
	} {
		r := runCheckCLI(t, 200, tc.target, "", 1, "--file", file, "--config-file", tc.path)
		if len(r.Blockers) == 0 || r.Blockers[0].Code != tc.code {
			t.Fatal("wrong preflight rejection")
		}
		var calls atomic.Int32
		code, out, diag := runFileDeploy(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if r.Method != "GET" {
				t.Error("uploaded despite preflight rejection")
			}
			fmt.Fprint(w, tc.target)
		}, file, "--config-file", tc.path)
		if code != 1 || out != "" || calls.Load() != 1 || strings.Contains(diag, "private-sentinel") || strings.Contains(diag, "raw-secret") {
			t.Fatal("unsafe upload preflight")
		}
	}
	runCheckCLI(t, 0, "", "", 2, "--file", file, "--config-file", path, "--config-file", path)
	for _, args := range [][]string{
		{"--config-file="}, {"--config-file", path, "--config-file", path},
		{"--config-file", path, "--expected-generation=0"},
		{"--config-file", path, "--request-id="},
		{"--config-file", path, "--expected-generation=5", "--expected-generation=7"},
		{"--config-file", path, "--expected-generation=7", "--request-id", uploadRetryID, "--request-id", uploadRetryID},
	} {
		code, _, diag := runFileDeploy(t, func(http.ResponseWriter, *http.Request) { t.Error("sent invalid arguments") }, file, args...)
		if code != 2 || strings.Contains(diag, "private-sentinel") {
			t.Fatal("invalid config argument accepted or logged")
		}
	}
}

// TestPatchRegistryRetry 连接重试复用同一请求体，绝不重新读取补丁或转述可能包含秘密的错误。
func TestPatchRegistryRetry(t *testing.T) {
	path := writePatchFile(t, `{"port":9090,"cmd":[],"envPatch":{"DROP":null,"KEY":"raw-secret"}}`)
	var original []byte
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			fmt.Fprint(w, targetWithConfig)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Contains(raw, []byte(`"configPatch":`)) || !bytes.Contains(raw, []byte(`"cmd":[]`)) || !bytes.Contains(raw, []byte(`"DROP":null`)) || !bytes.Contains(raw, []byte("raw-secret")) || !json.Valid(raw) {
			t.Error("invalid final deployment payload")
		}
		if posts.Add(1) == 1 {
			original = raw
			if err := os.Remove(path); err != nil {
				t.Error("patch file still open")
			}
			w.WriteHeader(503)
			return
		}
		if !bytes.Equal(original, raw) {
			t.Error("changed retry body")
		}
		w.Header().Set("X-Request-ID", "raw-secret")
		w.WriteHeader(409)
		fmt.Fprint(w, `{"error":"raw-secret"}`)
	}))
	defer server.Close()
	client, _ := New(server.URL, "fixture-token")
	client.Wait = func(context.Context, time.Duration) error { return nil }
	_, err := client.deployApplication(t.Context(), "example/app:v2", 7, uploadRetryID, path)
	if posts.Load() != 2 || err == nil || !strings.Contains(err.Error(), "409") || strings.Contains(err.Error(), "raw-secret") || strings.Contains(err.Error(), "private-sentinel") {
		t.Fatal("unsafe retry diagnostic")
	}
}
