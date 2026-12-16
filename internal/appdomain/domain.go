// Package appdomain 定义 Docker 应用单级域名与动态前缀的匹配规则。
package appdomain

import (
	"regexp"
	"strings"
)

var labelPattern = regexp.MustCompile("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")

// Valid 检查固定标签或末尾带一个 -* 的标签，至少为用户标识预留一位。
func Valid(pattern string) bool {
	label := strings.TrimSuffix(pattern, "-*")
	return len(pattern) <= 63 && labelPattern.MatchString(label) && !strings.HasPrefix(label, "xn--")
}

// Overlap 同时检测固定域名、嵌套前缀和同名绑定的冲突。
func Overlap(a, b string) bool {
	return a == b || covers(a, b) || covers(b, a)
}

// covers 只有连字符后跟非空、合法的用户标签时才属于该前缀。
func covers(pattern, label string) bool {
	prefix, ok := strings.CutSuffix(pattern, "*")
	if !ok || !strings.HasPrefix(label, prefix) {
		return false
	}
	tail := label[len(prefix):]
	return tail != "" && tail[0] != '-'
}

// Reserved 保护管理入口、静态项目、版本、默认应用及隧道演示站。
func Reserved(pattern, admin string) bool {
	return Overlap(pattern, "stack-nest") || Overlap(pattern, "stack-nest-*") ||
		strings.HasPrefix(pattern, "stack-nest-") || Overlap(pattern, "demo") ||
		Overlap(pattern, "localhost") || (admin != "" && Overlap(pattern, admin))
}

// Candidates 只枚举实际 Host 可以命中的索引键，不遍历全站规则。
func Candidates(label string) []string {
	if !labelPattern.MatchString(label) || strings.HasPrefix(label, "xn--") {
		return nil
	}
	keys := []string{label}
	for i := 1; i < len(label)-1; i++ {
		if label[i] == '-' && label[i-1] != '-' && label[i+1] != '-' {
			keys = append(keys, label[:i]+"-*")
		}
	}
	return keys
}
