// Package skills 分发部署 Skill，只用实例配置的管理域名预填安装包。
package skills

import (
	"archive/zip"
	"bytes"
	"embed"
	"strings"
	"sync"

	"stacknest/server/internal/config"
)

// 只嵌入明确列出的公共文件，避免把日后新增的本机配置或凭据带入下载包。
//
//go:embed stacknest-deploy/SKILL.md stacknest-deploy/agents/openai.yaml stacknest-deploy/references/local-config.md stacknest-deploy/references/static.md stacknest-deploy/references/docker.md stacknest-deploy/LICENSE stacknest-deploy/NOTICE
var source embed.FS

// NewBundle 按实例缓存 ZIP，不从请求头、邀请链接或用户会话推断凭据的发送地址。
func NewBundle(adminDomain string) func() ([]byte, error) {
	return sync.OnceValues(func() ([]byte, error) {
		return buildArchive(strings.ToLower(adminDomain))
	})
}

// buildArchive 使用固定路径生成可直接解压安装的 Skill 目录。
func buildArchive(domain string) ([]byte, error) {
	var output bytes.Buffer
	writer := zip.NewWriter(&output)
	for _, name := range []string{
		"stacknest-deploy/SKILL.md",
		"stacknest-deploy/agents/openai.yaml",
		"stacknest-deploy/references/local-config.md",
		"stacknest-deploy/references/static.md",
		"stacknest-deploy/references/docker.md",
		"stacknest-deploy/LICENSE",
		"stacknest-deploy/NOTICE",
	} {
		data, err := source.ReadFile(name)
		if err != nil {
			return nil, err
		}
		if name == "stacknest-deploy/references/local-config.md" && config.ValidHostname(domain) && strings.Contains(domain, ".") {
			data = bytes.Replace(data, []byte("默认管理端：未设置"), []byte("默认管理端：https://"+domain), 1)
		}
		header := &zip.FileHeader{Name: name, Method: zip.Deflate}
		header.SetMode(0o644)
		file, err := writer.CreateHeader(header)
		if err != nil {
			return nil, err
		}
		if _, err := file.Write(data); err != nil {
			return nil, err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}
