package deployclient

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

const checkTarget = `{"appId":"app-fixture","slug":"demo","generation":7,"status":"empty","canUploadImage":true,"canDeployImage":true,"port":8080,"dataPath":"/data","extraDataPaths":["/db","/files"],"image":"private-sentinel","error":"private-sentinel"}`

// runCheckCLI 用真实命令入口核对网络边界、凭据脱敏、JSON 格式和退出码。
func runCheckCLI(t *testing.T, status int, body, query string, wantExit int, args ...string) appCheckReport {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/api/app-deploy/v1/app" || r.URL.RawQuery != query || r.ContentLength != 0 || r.Header.Get("Authorization") != "Bearer fixture-token" {
			t.Error("expected only authenticated app status with no request body")
		}
		if status == 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("X-Request-ID", "private-sentinel")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	defer server.Close()
	t.Setenv("STACKNEST_URL", server.URL)
	t.Setenv("STACKNEST_DEPLOY_TOKEN", "fixture-token")
	var out, stderr bytes.Buffer
	exit := Main(context.Background(), append([]string{"app", "check"}, args...), &out, &stderr)
	for _, value := range []string{"fixture-token", "private-sentinel", "PASSWORD=", "raw-secret"} {
		if strings.Contains(out.String()+stderr.String(), value) {
			t.Fatal("sensitive input leaked")
		}
	}
	var wantCalls int32 = 1
	if status == 0 {
		wantCalls = 0
	}
	var report appCheckReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil || exit != wantExit || calls.Load() != wantCalls {
		t.Fatalf("exit=%d calls=%d json=%q stderr=%q err=%v", exit, calls.Load(), out.String(), stderr.String(), err)
	}
	if report.Blockers == nil || report.Warnings == nil || report.OK != (exit == 0) || report.OK != (len(report.Blockers) == 0) || !bytes.Contains(out.Bytes(), []byte(`"runtimeVerified": false`)) {
		t.Fatalf("inconsistent report %s", out.String())
	}
	return report
}

// writeCheckFile 写入临时镜像包，文件名用于验证诊断不会暴露本地路径。
func writeCheckFile(t *testing.T, data []byte) string {
	t.Helper()
	filename := filepath.Join(t.TempDir(), "private-sentinel.TAR")
	if err := os.WriteFile(filename, data, 0600); err != nil {
		t.Fatal(err)
	}
	return filename
}

// TestAppCheckReadOnly 验证两种 docker save 布局、代次绑定、精确卷匹配以及只输出允许的镜像字段。
func TestAppCheckReadOnly(t *testing.T) {
	for _, oci := range []bool{false, true} {
		parts, size := checkImageParts(t, oci, "amd64", `{"Env":["PASSWORD=raw-secret"],"Cmd":["raw-secret"],"Labels":{"key":"private-sentinel"},"Volumes":{"/db":{},"/data":{}},"ExposedPorts":{"8080/tcp":{},"80":{},"80/tcp":{},"53/udp":{}}}`)
		data := checkTarBytes(t, parts...)
		file := writeCheckFile(t, data)
		r := runCheckCLI(t, 200, checkTarget, "generation=7", 0, "--file", file, "--expected-generation", "7")
		if r.AppID != "app-fixture" || r.Slug != "demo" || r.Generation != 7 || r.Port != 8080 || len(r.Warnings) != 0 || r.ArchiveBytes != int64(len(data)) || r.Image == nil {
			t.Fatal("target", r)
		}
		image := r.Image
		if image.OS != "linux" || image.Architecture != "amd64" || image.SizeBytes != size || !slices.Equal(image.Ports, []int{80, 8080}) || !slices.Equal(image.Volumes, []string{"/data", "/db"}) {
			t.Fatal("image", image)
		}
	}
}

// TestAppCheckFindings 只有平台和卷不匹配会阻断，端口缺失、不匹配或仅有 UDP 都只提示。
func TestAppCheckFindings(t *testing.T) {
	for _, tc := range []struct {
		arch, settings, blocker, warning string
	}{
		{"amd64", `{}`, "", "port_undeclared"},
		{"amd64", `{"ExposedPorts":{"8080/udp":{}}}`, "", "port_undeclared"},
		{"amd64", `{"ExposedPorts":{"80/tcp":{}}}`, "", "port_mismatch"},
		{"arm64", `{"Volumes":{"/files":{}}}`, "platform", "port_undeclared"},
		{"amd64", `{"Volumes":{"/data/child":{},"/db":{},"/fixture-token":{}}}`, "volumes", "port_undeclared"},
	} {
		parts, _ := checkImageParts(t, false, tc.arch, tc.settings)
		file := writeCheckFile(t, checkTarBytes(t, parts...))
		exit := 0
		if tc.blocker != "" {
			exit = 1
		}
		r := runCheckCLI(t, 200, checkTarget, "", exit, "--file", file)
		if len(r.Warnings) != 1 || r.Warnings[0].Code != tc.warning || len(r.Blockers) != exit || exit > 0 && r.Blockers[0].Code != tc.blocker {
			t.Fatal("findings", r)
		}
		if tc.blocker == "volumes" && !strings.Contains(r.Blockers[0].Message, "/data/child") {
			t.Fatal("missing unmatched volume")
		}
	}
}

// TestAppCheckTargetGuards 目标未获授权、代次冲突和运行中任务都应在打开本地文件前停止。
func TestAppCheckTargetGuards(t *testing.T) {
	for _, tc := range []struct {
		status        int
		body, blocker string
	}{
		{401, `{"error":"private-sentinel fixture-token"}`, "authentication"},
		{403, `{"error":"private-sentinel"}`, "permission"},
		{409, `{"error":"private-sentinel"}`, "generation"},
		{200, strings.Replace(checkTarget, `"generation":7`, `"generation":8`, 1), "generation"},
		{200, strings.Replace(checkTarget, `"canUploadImage":true`, `"canUploadImage":false`, 1), "permission"},
		{200, strings.Replace(checkTarget, `"canUploadImage":true,`, "", 1), "permission"},
		{200, strings.Replace(checkTarget, "empty", "deploying", 1), "busy"},
		{200, strings.Replace(checkTarget, "empty", "pending", 1), "busy"},
		{200, `{"error":"private-sentinel"}`, "status"},
	} {
		r := runCheckCLI(t, tc.status, tc.body, "generation=7", 1, "--file", "private-sentinel.tar", "--expected-generation=7")
		if len(r.Blockers) != 1 || r.Blockers[0].Code != tc.blocker || r.Image != nil {
			t.Fatal("target guard", r)
		}
	}
}

// TestAppCheckArgumentsAndFile 参数错误不发请求，文件无效时返回稳定的阻断代码。
func TestAppCheckArgumentsAndFile(t *testing.T) {
	for _, args := range [][]string{
		nil, {"--image", "private-sentinel"}, {"--file", "x.tar", "--no-wait"},
		{"--file", "x.tar", "--expected-generation", "0"}, {"--file", "x.tar", "--expected-generation=-1"},
		{"--file", "x.tar", "--file", "y.tar"}, {"--file", "x.tar", "--expected-generation=private-sentinel"},
	} {
		r := runCheckCLI(t, 0, "", "", 2, args...)
		if r.Blockers[0].Code != "arguments" {
			t.Fatal(r)
		}
	}
	wrongExt := filepath.Join(t.TempDir(), "private-sentinel.zip")
	if err := os.WriteFile(wrongExt, []byte("private-sentinel"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{wrongExt, t.TempDir(), writeCheckFile(t, nil), filepath.Join(t.TempDir(), "private-sentinel.tar")} {
		r := runCheckCLI(t, 200, checkTarget, "", 1, "--file", file)
		if r.Blockers[0].Code != "file" {
			t.Fatal(r)
		}
	}
	r := runCheckCLI(t, 200, checkTarget, "", 1, "--file", writeCheckFile(t, []byte("private-sentinel")))
	if r.Blockers[0].Code != "archive" {
		t.Fatal(r)
	}
}

// TestAppCheckImageSize 用仅含文件头的层触发逻辑大小限制，无需创建实际的超大文件。
func TestAppCheckImageSize(t *testing.T) {
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	if err := w.WriteHeader(&tar.Header{Name: "private-sentinel", Size: maxAppImageBytes + 1}); err != nil {
		t.Fatal(err)
	}
	items, _ := checkImageParts(t, false, "amd64", `{}`)
	items[1].data = buf.Bytes()
	file := writeCheckFile(t, checkTarBytes(t, items...))
	r := runCheckCLI(t, 200, checkTarget, "", 1, "--file", file)
	if r.Blockers[0].Code != "image_size" || r.Image != nil {
		t.Fatal(r)
	}
}
