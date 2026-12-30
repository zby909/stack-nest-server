package staticdeploy

import (
	"context"
	"encoding/json"
	"html"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"stacknest/server/internal/project"
)

// prepareEntry 只接受本次解压后实际存在的入口，在私有目录生成可独立发布的版本。
func (d *Deployer) prepareEntry(ctx context.Context, directory, selected string) (string, error) {
	root, err := detectSiteRoot(directory)
	if err != nil {
		return "", err
	}
	if root == "" {
		prefix, err := entryPrefix(directory)
		if err != nil {
			return "", err
		}
		root = filepath.Join(directory, prefix)
		// __MACOSX 等隐藏目录会干扰原来的单目录检测，剥掉包装后再确认默认首页。
		if prefix == "" || !isRegularFile(filepath.Join(root, "index.html")) {
			return d.prepareSelectedEntry(ctx, root, prefix, selected)
		}
	}
	if selected != "" {
		return "", project.NewInvalidArchiveError("已识别默认首页 index.html，无需另选首页")
	}
	return root, nil
}

// prepareSelectedEntry 在缺少默认首页时列出候选或按包内完整路径生成入口。
func (d *Deployer) prepareSelectedEntry(ctx context.Context, root, prefix, selected string) (string, error) {
	candidates, stats, err := entryCandidates(ctx, root, prefix)
	if err != nil {
		return "", err
	}
	if len(candidates) == 0 {
		return "", project.NewInvalidArchiveError("压缩包中没有可用的 HTML 首页，请添加 .html 或 .htm 文件")
	}
	if stats.Count >= d.config.MaxFiles || stats.Bytes >= d.config.MaxBytes {
		return "", project.NewInvalidArchiveError("没有空间生成首页，请将首页改名为 index.html 后重新打包")
	}
	if selected == "" {
		// 预留错误字段及 JSON 封装空间，避免 CLI 读到不完整的候选列表。
		if body, err := json.Marshal(candidates); err != nil || len(body) > 900<<10 {
			return "", project.NewInvalidArchiveError("可选页面路径过多或过长，请将首页改名为 index.html 后重新打包")
		}
		return "", &project.EntryRequiredError{Entries: candidates}
	}
	if !slices.Contains(candidates, selected) {
		return "", project.NewInvalidArchiveError("所选首页不在压缩包的可用 HTML 文件中，请重新选择")
	}
	relative := strings.TrimPrefix(selected, prefix)
	remaining := d.config.MaxBytes - stats.Bytes
	if !strings.Contains(relative, "/") {
		// 原文件也要保留，站内链接仍可使用上传前的文件名。
		err = prepareHTML(ctx, d.config.Guard, filepath.Join(root, relative), root, 1, remaining)
	} else {
		err = writeEntryRedirect(root, relative, remaining)
	}
	return root, err
}

// hiddenEntry 过滤静态站点不提供的隐藏路径和 macOS 打包时附带的元数据。
func hiddenEntry(name string) bool {
	return strings.HasPrefix(name, ".") || name == "__MACOSX"
}

// entryPrefix 仅剥掉单层外包装，避免丢掉页面同级的资源和其他目录。
func entryPrefix(directory string) (string, error) {
	items, err := os.ReadDir(directory)
	if err != nil {
		return "", err
	}
	prefix := ""
	for _, item := range items {
		if hiddenEntry(item.Name()) {
			continue
		}
		if !item.IsDir() || prefix != "" {
			return "", nil
		}
		prefix = item.Name() + "/"
	}
	return prefix, nil
}

// entryCandidates 使用归档内完整路径供客户端回传，所有文件（含隐藏文件）都计入限额。
func entryCandidates(ctx context.Context, directory, prefix string) ([]string, project.PublishedFiles, error) {
	var candidates []string
	var stats project.PublishedFiles
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, stats, err
	}
	defer root.Close()
	err = fs.WalkDir(root.FS(), ".", func(name string, item fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == "index.html" {
			return project.NewInvalidArchiveError("首页路径 index.html 已被占用，请检查同名目录")
		}
		if item.IsDir() {
			return nil
		}
		info, err := item.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return project.NewInvalidArchiveError("压缩包中不允许包含链接或特殊文件")
		}
		stats.Count++
		stats.Bytes += info.Size()
		switch strings.ToLower(path.Ext(name)) {
		case ".html", ".htm":
		default:
			return nil
		}
		full := prefix + name
		if info.Size() == 0 || len(full) > 1024 || !utf8.ValidString(full) || strings.IndexFunc(full, unicode.IsControl) >= 0 ||
			strings.HasPrefix(name, "api/") || strings.HasPrefix(name, "sites/") || slices.ContainsFunc(strings.Split(name, "/"), hiddenEntry) {
			return nil
		}
		candidates = append(candidates, full)
		return nil
	})
	return candidates, stats, err
}

// writeEntryRedirect 在原目录打开嵌套页面，保持相对资源路径、查询参数及哈希路由。
func writeEntryRedirect(root, name string, remaining int64) error {
	target := (&url.URL{Path: "/" + name}).EscapedPath()
	scriptURL, err := json.Marshal(target)
	if err != nil {
		return err
	}
	safeURL := html.EscapeString(target)
	body := "<!doctype html><meta charset=utf-8><title>打开首页</title>" +
		"<script>location.replace(" + string(scriptURL) + "+location.search+location.hash)</script>" +
		"<noscript><meta http-equiv=\"refresh\" content=\"0;url=" + safeURL + "\"></noscript>" +
		"<a href=\"" + safeURL + "\">打开首页</a>"
	if int64(len(body)) > remaining {
		return project.NewInvalidArchiveError("生成首页后超出发布大小限制")
	}
	f, err := os.OpenFile(filepath.Join(root, "index.html"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(body)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}
