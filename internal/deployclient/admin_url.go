package deployclient

import (
	"errors"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var (
	errAdminURL = errors.New("请将 --url 或 STACKNEST_URL 设为带 HTTPS 协议的管理端根地址，例如 https://stack-nest.example.com。HTTP 仅限 localhost 或回环地址的本机隧道")
	projectPage = regexp.MustCompile(`^/projects/[a-z0-9](?:[a-z0-9-]{0,50}[a-z0-9])?(?:/(?:overview|versions|files|activity|settings))?$`)
	appPage     = regexp.MustCompile(`^/apps/[a-f0-9]{8}-(?:[a-f0-9]{4}-){3}[a-f0-9]{12}(?:/(?:overview|logs|automation))?$`)
)

// adminPage 只接受根路径和 web/src/lib/router.ts 中的完整后台路由。
func adminPage(path string) bool {
	switch path {
	case "", "/", "/projects", "/apps", "/activity", "/users", "/system", "/network":
		return true
	}
	return projectPage.MatchString(path) || appPage.MatchString(path)
}

// adminOrigin 仅保留原协议、主机和端口，页面中的项目或应用标识不参与部署。
func adminOrigin(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	// 解析前拒绝转义、反斜杠及空查询或片段，避免解码后的路径命中白名单。
	if strings.ContainsAny(raw, `%\?#`) {
		return "", errAdminURL
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.HasSuffix(u.Host, ":") || !adminPage(u.Path) {
		return "", errAdminURL
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return "", errAdminURL
		}
	}
	local := u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return "", errAdminURL
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host}).String(), nil
}
