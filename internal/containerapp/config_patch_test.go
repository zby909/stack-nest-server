package containerapp

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"stacknest/server/internal/storage"
)

// TestConfigPatchRejectsAmbiguity 校验私有文件与 API 共用的严格白名单，错误不回显输入。
func TestConfigPatchRejectsAmbiguity(t *testing.T) {
	for i, raw := range []string{
		`null`, `{}`, `{"envPatch":{}}`, `{"port":8080} {}`, `{"Port":80}`, `{"port":80,"port":90}`,
		`{"port":80,"healthPath":null}`, `{"dataPath":null,"cmd":[]}`, `{"cmd":["ok",null]}`, `{"port":true}`,
		`{"cmd":"private-sentinel"}`, `{"envPatch":{"KEY":"private-sentinel","KEY":null}}`, `{"envPatch":{"KEY":1}}`,
		`{"env":{"KEY":"private-sentinel"}}`, `{"replaceEnv":true}`, `{"registry":{"password":"private-sentinel"}}`,
		`{"memoryMiB":128}`, `{"cpus":1}`, `{"startupTimeoutSeconds":60}`, `{"slug":"other"}`, `{"image":"other:v1"}`,
		`{"envPatch":{"private-sentinel":"\ud800"}}`, `{"cmd":["` + strings.Repeat("x", ConfigJSONLimit) + `"]}`,
	} {
		if _, err := ParseConfigPatch([]byte(raw)); !errors.Is(err, ErrInvalid) || strings.Contains(err.Error(), "private-sentinel") {
			t.Fatalf("unexpected parse result for case %d", i)
		}
	}
}

// TestConfigPatchMerge 用完整配置检查保留、覆盖、删除、清空以及合并后的跨字段约束。
func TestConfigPatchMerge(t *testing.T) {
	base := testSpec()
	base.Env = map[string]string{"KEEP": "original", "DROP": "old", "EDIT": "old"}
	base.DataPath, base.ExtraDataPaths = "/data", []string{"/cache"}
	base.Cmd, base.Entrypoint = []string{"run"}, []string{"boot"}
	base.HealthPath = "/status"
	patch, err := ParseConfigPatch([]byte(`{"port":4321,"healthPath":"","extraDataPaths":[],"cmd":[],"envPatch":{"DROP":null,"EDIT":"","NEW":"added"}}`))
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(patch)
	if err != nil || !strings.Contains(string(encoded), `"cmd":[]`) || strings.Contains(string(encoded), `"entrypoint"`) {
		t.Fatal("lost explicit array clearing or changed omitted arguments")
	}
	spec, err := patch.Merge(base)
	if err != nil || spec.Port != 4321 || spec.HealthPath != "" || spec.DataPath != "/data" || len(spec.ExtraDataPaths) != 0 || len(spec.Cmd) != 0 || !slices.Equal(spec.Entrypoint, base.Entrypoint) || spec.Image != base.Image || spec.Registry != base.Registry || spec.MemoryMiB != base.MemoryMiB || spec.CPUs != base.CPUs {
		t.Fatal("incorrect merged settings")
	}
	if v, ok := spec.Env["EDIT"]; !ok || v != "" || len(spec.Env) != 3 || spec.Env["KEEP"] != "original" || spec.Env["NEW"] != "added" || base.Env["EDIT"] != "old" || base.Env["DROP"] != "old" {
		t.Fatal("incorrect environment merge or mutated baseline")
	}
	for _, raw := range []string{`{"port":0}`, `{"healthPath":"//external"}`, `{"dataPath":""}`, `{"dataPath":"/cache/db"}`, `{"extraDataPaths":["/data/child"]}`, `{"entrypoint":[""]}`, `{"cmd":["run","\u0000"]}`, `{"envPatch":{"invalid-key":null}}`, `{"envPatch":{"X":"` + strings.Repeat("p", 4097) + `"}}`} {
		p, err := ParseConfigPatch([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = p.Merge(base); !errors.Is(err, ErrInvalid) {
			t.Fatal("invalid merged config accepted")
		}
	}
}

// TestConfigPatchReceipt 规范化 JSON，不把省略、清空或不同请求混成相同回执。
func TestConfigPatchReceipt(t *testing.T) {
	s := New(nil, nil, "fixture-only-signing-key", nil, nil)
	// mac 只比较回执，不记录补丁和摘要。
	mac := func(raw, request string) string {
		t.Helper()
		input := ImageUpdate{ConfigPatch: json.RawMessage(raw), RequestID: request}
		if _, err := s.bindConfiguration(&input, "app", false); !errors.Is(err, ErrConfigureDenied) {
			t.Fatal("permission not enforced")
		}
		if _, err := s.bindConfiguration(&input, "app", true); err != nil || len(input.ConfigMAC) != 64 {
			t.Fatal("missing receipt binding")
		}
		return input.ConfigMAC
	}
	first := mac(`{"cmd":[],"envPatch":{"K":null,"V":""}}`, "one")
	if first != mac(`{ "envPatch": {"V":"", "K":null}, "cmd": [] }`, "one") || first == mac(`{"envPatch":{"K":null,"V":""}}`, "one") || first == mac(`{"cmd":[],"envPatch":{"K":"","V":""}}`, "one") || first == mac(`{"cmd":[],"envPatch":{"K":null,"V":""}}`, "two") {
		t.Fatal("incorrect receipt binding")
	}
}

// TestCancelPatchedFirstDeployment 没有活动版本时取消排队任务也须恢复空应用的密文。
func TestCancelPatchedFirstDeployment(t *testing.T) {
	id, secret := "0c2d84bb-15a1-492b-938a-83282600c112", "fixture-only-cancellation-key"
	before := testSpec()
	before.Image, before.Registry = "", nil
	previous, err := seal(secret, id, before)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := seal(secret, id, testSpec())
	if err != nil {
		t.Fatal(err)
	}
	store := &testStore{value: App{ID: id, Generation: 2, Status: "pending", Action: "deploy", PreviousSealed: previous, Sealed: candidate}}
	svc := New(store, &cancelRuntime{}, secret, storage.New(t.TempDir()), nil)
	app, err := svc.Cancel(t.Context(), id, Actor{}, 2)
	if err != nil || !app.Canceled || app.Sealed != previous || !app.AcceptsArchive() || app.Image != "" {
		t.Fatal("empty baseline not restored")
	}
}
