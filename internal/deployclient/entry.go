package deployclient

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"path"
	"strconv"
	"strings"
	"unicode"

	"stacknest/server/internal/storage"
)

// validEntryPath 保留原始包内路径，不做路径清理或文件名猜测，最终由服务端匹配。
func validEntryPath(name string) bool {
	if len(name) > 1024 || !fs.ValidPath(name) || strings.ContainsAny(name, "\\:") || strings.ContainsFunc(name, unicode.IsControl) {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") || part == "__MACOSX" {
			return false
		}
	}
	ext := strings.ToLower(path.Ext(name))
	return ext == ".html" || ext == ".htm"
}

// entryPrompt 逐项读取有界错误响应，引用候选路径，不将文件名拼入可执行命令。
func (c *Client) entryPrompt(data json.RawMessage) string {
	const invalid = "管理端未提供有效的首页候选，请检查压缩包"
	decoder := json.NewDecoder(bytes.NewReader(data))
	if first, err := decoder.Token(); err != nil || first != json.Delim('[') {
		return invalid
	}
	var list strings.Builder
	for i := 0; decoder.More(); i++ {
		var name string
		if i >= storage.MaxFiles || decoder.Decode(&name) != nil {
			return invalid
		}
		if !validEntryPath(name) || strings.Contains(name, c.Token) {
			continue
		}
		list.WriteString("\n  ")
		list.WriteString(strconv.Quote(name))
	}
	if list.Len() == 0 {
		return invalid
	}
	return "未找到默认 index.html，请选择一个 HTML 首页。可选路径如下" + list.String() +
		"\n保留原文件、参数和续传收据，在原命令后追加 --entry \"包内完整路径\" 重试。"
}
