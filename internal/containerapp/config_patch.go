package containerapp

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"strings"
)

var ErrConfigureDenied = errors.New("此 Token 未获准修改应用配置，请签发勾选“允许修改应用配置”的应用 Token")

// ConfigPatch 仅列出可委托字段。省略保留原值，空字符串或空数组按字段语义清除。
type ConfigPatch struct {
	Port           *int               `json:"port,omitempty"`
	HealthPath     *string            `json:"healthPath,omitempty"`
	DataPath       *string            `json:"dataPath,omitempty"`
	ExtraDataPaths []string           `json:"extraDataPaths,omitzero"`
	Cmd            []string           `json:"cmd,omitzero"`
	Entrypoint     []string           `json:"entrypoint,omitzero"`
	EnvPatch       map[string]*string `json:"envPatch,omitzero"`
}

// ParseConfigPatch 严格检查大小写、重复键、类型和空值，不向调用者返回解析器中的私有内容。
func ParseConfigPatch(raw []byte) (ConfigPatch, error) {
	var patch ConfigPatch
	bad := invalid("配置补丁须为非空 JSON 对象，请核对字段名、类型和大小，仅 envPatch 的单个值允许 null")
	if len(raw) > ConfigJSONLimit || jsonv2.Unmarshal(raw, &patch, jsonv2.RejectUnknownMembers(true)) != nil {
		return ConfigPatch{}, bad
	}
	if patch.Port == nil && patch.HealthPath == nil && patch.DataPath == nil && patch.ExtraDataPaths == nil && patch.Cmd == nil && patch.Entrypoint == nil && len(patch.EnvPatch) == 0 {
		return ConfigPatch{}, bad
	}
	// JSON null 在普通解码时会变成零值，不能让它静默清除参数或跳过补丁。
	d := jsontext.NewDecoder(bytes.NewReader(raw))
	for {
		t, err := d.ReadToken()
		if err == io.EOF {
			return patch, nil
		}
		if err != nil || t.Kind() == 'n' && !strings.HasPrefix(string(d.StackPointer()), "/envPatch/") {
			return ConfigPatch{}, bad
		}
	}
}

// Merge 在副本上合并，客户端只提供状态可见的字段，服务端使用解密后的完整配置。
func (p ConfigPatch) Merge(spec Spec) (Spec, error) {
	if p.Port != nil {
		spec.Port = *p.Port
	}
	if p.HealthPath != nil {
		spec.HealthPath = *p.HealthPath
	}
	if p.DataPath != nil {
		spec.DataPath = *p.DataPath
	}
	if p.ExtraDataPaths != nil {
		spec.ExtraDataPaths = p.ExtraDataPaths
	}
	if p.Cmd != nil {
		spec.Cmd = p.Cmd
	}
	if p.Entrypoint != nil {
		spec.Entrypoint = p.Entrypoint
	}
	if p.EnvPatch != nil {
		var err error
		spec.Env, err = patchEnvironment(spec.Env, p.EnvPatch)
		if err != nil {
			return Spec{}, err
		}
	}
	return spec, spec.validateConfiguration()
}

// bindConfiguration 用服务端密钥绑定规范补丁与本次请求，不在回执保存明文或可离线猜测的裸摘要。
func (s *Service) bindConfiguration(input *ImageUpdate, appID string, allowed bool) (ConfigPatch, error) {
	input.ConfigMAC = ""
	if input.ConfigPatch == nil {
		return ConfigPatch{}, nil
	}
	if !allowed {
		return ConfigPatch{}, ErrConfigureDenied
	}
	patch, err := ParseConfigPatch(input.ConfigPatch)
	if err != nil {
		return ConfigPatch{}, err
	}
	canonical, err := json.Marshal(patch)
	if err != nil {
		return ConfigPatch{}, invalid("配置补丁无效")
	}
	mac := hmac.New(sha256.New, []byte(s.secret))
	io.WriteString(mac, "stacknest-app-patch-v1\x00"+appID+"\x00"+input.RequestID+"\x00")
	mac.Write(canonical)
	input.ConfigMAC = hex.EncodeToString(mac.Sum(nil))
	return patch, nil
}
