package deployclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"stacknest/server/internal/resumable"
)

const uploadRetryID = "9141325f-e65d-4bca-b521-d581cc47ed39"

// runFileDeploy 通过 CLI 入口验证标准输出和诊断分流，不等待后台任务。
func runFileDeploy(t *testing.T, handler http.HandlerFunc, file string, args ...string) (int, string, string) {
	t.Helper()
	server := httptest.NewServer(handler)
	defer server.Close()
	t.Setenv("STACKNEST_URL", server.URL)
	t.Setenv("STACKNEST_DEPLOY_TOKEN", "fixture-token")
	var out, stderr bytes.Buffer
	command := []string{"app", "deploy", "--file", file, "--no-wait"}
	code := Main(context.Background(), append(command, args...), &out, &stderr)
	return code, out.String(), stderr.String()
}

// TestDeployFileBlocksBeforeUpload 非法归档、平台和卷冲突必须在创建上传前停止，显式请求编号也不能绕过检查。
func TestDeployFileBlocksBeforeUpload(t *testing.T) {
	parts, _ := checkImageParts(t, false, "arm64", `{"Env":["private-sentinel"],"Volumes":{"/data/sub":{}}}`)
	for _, tc := range []struct {
		data []byte
		want string
		args []string
	}{
		{[]byte("private-sentinel"), "[archive]", nil},
		{checkTarBytes(t, parts...), "[platform]", nil},
		{checkTarBytes(t, parts...), "[volumes]", []string{"--expected-generation", "7", "--request-id", uploadRetryID}},
		{[]byte("private-sentinel"), "代次已变化", []string{"--expected-generation", "5", "--request-id", uploadRetryID}},
	} {
		var calls atomic.Int32
		code, out, diag := runFileDeploy(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if r.Method != "GET" || r.URL.RequestURI() != appAPIPrefix+"app" {
				t.Error("unexpected request", r.Method, r.URL.Path)
				w.WriteHeader(400)
				return
			}
			fmt.Fprint(w, checkTarget)
		}, writeCheckFile(t, tc.data), tc.args...)
		if code != 1 || calls.Load() != 1 || out != "" || !strings.Contains(diag, tc.want) || strings.Contains(diag, "private-sentinel") {
			t.Fatalf("exit=%d requests=%d out=%q stderr=%q", code, calls.Load(), out, diag)
		}
	}
}

// TestDeployFileIncompleteReplay 旧基线只允许读完整回执，收到未完成的偏移也不能补传新分片。
func TestDeployFileIncompleteReplay(t *testing.T) {
	file := writeCheckFile(t, []byte("fixture"))
	var calls atomic.Int32
	code, out, diag := runFileDeploy(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.Method + " " + r.URL.RequestURI() {
		case "GET " + appAPIPrefix + "app":
			fmt.Fprint(w, checkTarget)
		case "POST " + appAPIPrefix + "uploads":
			json.NewEncoder(w).Encode(Status{ID: uploadRetryID, Size: 7, ChunkSize: resumable.ChunkSize})
		default:
			t.Error("attempted to upload on old generation")
			w.WriteHeader(400)
		}
	}, file, "--expected-generation", "6", "--request-id", uploadRetryID)
	if code != 1 || calls.Load() != 2 || out != "" || !strings.Contains(diag, "完整上传回执") {
		t.Fatalf("incomplete replay: exit=%d requests=%d stderr=%s", code, calls.Load(), diag)
	}
}

// TestDeployFilePreflightAndReplay 验证复用状态及文件、完整摘要和上传字节，已提交的原请求只取回回执。
func TestDeployFilePreflightAndReplay(t *testing.T) {
	for _, replay := range []bool{false, true} {
		parts, _ := checkImageParts(t, true, "amd64", `{"Labels":{"Type":"A","type":"B"},"Volumes":{"/db":{}},"ExposedPorts":{"80/tcp":{}}}`)
		data := checkTarBytes(t, parts...)
		args := []string{"--expected-generation", "7"}
		target := checkTarget
		if replay {
			target = strings.Replace(strings.Replace(target, `"generation":7`, `"generation":8`, 1), "empty", "deploying", 1)
			args = append(args, "--request-id", uploadRetryID)
		}
		var calls atomic.Int32
		var mu sync.Mutex
		var id string
		file := writeCheckFile(t, data)
		code, out, diag := runFileDeploy(t, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			calls.Add(1)
			switch r.Method + " " + r.URL.RequestURI() {
			case "GET " + appAPIPrefix + "app":
				// Unix 允许移动已打开文件，原路径消失后预检、摘要和上传仍应成功。
				if runtime.GOOS != "windows" {
					if err := os.Rename(file, file+".moved"); err != nil {
						t.Error(err)
					}
				}
				fmt.Fprint(w, target)
			case "POST " + appAPIPrefix + "uploads":
				var input struct {
					ID, SHA256         string
					ExpectedGeneration int64
				}
				if json.NewDecoder(r.Body).Decode(&input) != nil || input.ID == "" || input.ExpectedGeneration != 7 || input.SHA256 != fmt.Sprintf("%x", sha256.Sum256(data)) || replay && input.ID != uploadRetryID {
					t.Error("wrong upload metadata")
				}
				id = input.ID
				status := Status{ID: id, Size: int64(len(data)), ChunkSize: resumable.ChunkSize}
				if replay {
					status.Offset, status.Completed = status.Size, true
				}
				json.NewEncoder(w).Encode(status)
			case "PATCH " + appAPIPrefix + "uploads/" + id:
				chunk, err := io.ReadAll(r.Body)
				if err != nil || replay || !bytes.Equal(chunk, data) || r.Header.Get("Upload-Offset") != "0" {
					t.Error("wrong chunk or unexpected replay")
				}
				json.NewEncoder(w).Encode(Status{ID: id, Size: int64(len(data)), Offset: int64(len(data)), ChunkSize: resumable.ChunkSize})
			case "POST " + appAPIPrefix + "deploy":
				var body struct {
					RequestID, ImageUploadID string
					ExpectedGeneration       int64
				}
				if json.NewDecoder(r.Body).Decode(&body) != nil || body.RequestID != id || body.ImageUploadID != id || body.ExpectedGeneration != 7 {
					t.Error("changed original request or baseline")
				}
				fmt.Fprint(w, `{"appId":"app-fixture","slug":"demo","generation":8,"status":"pending"}`)
			default:
				t.Error("unexpected request", r.Method, r.URL.Path)
				w.WriteHeader(400)
			}
		}, file, args...)
		want := int32(4)
		if replay {
			want = 3
		}
		var receipt Application
		if code != 0 || calls.Load() != want || json.Unmarshal([]byte(out), &receipt) != nil || receipt.Generation != 8 || strings.Contains(out, "warnings") || strings.Contains(diag, "port_mismatch") == replay {
			t.Fatalf("replay=%t exit=%d requests=%d out=%s stderr=%s", replay, code, calls.Load(), out, diag)
		}
	}
}
