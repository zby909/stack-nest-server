package containerapp

import (
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

// DataPaths 保留首个目录的历史含义，额外目录按目标路径绑定。
func (s Spec) DataPaths() []string {
	if s.DataPath == "" {
		return nil
	}
	return append([]string{s.DataPath}, s.ExtraDataPaths...)
}

// validateContainer 限制挂载目标与参数，不接收宿主路径或 shell 命令字符串。
func (s Spec) validateContainer() error {
	if len(s.ExtraDataPaths) > 7 || len(s.ExtraDataPaths) > 0 && s.DataPath == "" {
		return invalid("请先填写主目录，总计最多 8 个持久化目录")
	}
	dirs := s.DataPaths()
	for i, dir := range dirs {
		if len(dir) > 4096 || !strings.HasPrefix(dir, "/") || path.Clean(dir) != dir || strings.ContainsAny(dir, "\\:") || strings.ContainsFunc(dir, unicode.IsControl) || !utf8.ValidString(dir) {
			return invalid("数据目录须为容器内的绝对路径")
		}
		for _, reserved := range []string{"/", "/proc", "/sys", "/dev", "/etc", "/bin", "/sbin", "/usr", "/run", "/var/run"} {
			if dir == reserved || reserved != "/" && strings.HasPrefix(dir, reserved+"/") {
				return invalid("不能将系统目录设为持久化目录")
			}
		}
		for _, other := range dirs[:i] {
			if strings.HasPrefix(dir+"/", other+"/") || strings.HasPrefix(other+"/", dir+"/") {
				return invalid("持久化目录不能重复或相互嵌套")
			}
		}
	}
	size := 0
	for _, args := range [][]string{s.Cmd, s.Entrypoint} {
		if len(args) > 128 || len(args) > 0 && strings.TrimSpace(args[0]) == "" {
			return invalid("启动参数最多 128 项，首项不能为空")
		}
		for _, arg := range args {
			size += len(arg)
			if size > 16384 || len(arg) > 4096 || strings.ContainsRune(arg, 0) || !utf8.ValidString(arg) {
				return invalid("启动参数格式无效或超过长度限制")
			}
		}
	}
	return nil
}
