package staticdeploy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"html"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"stacknest/server/internal/project"
)

// entryContent 读取测试站点内的文件，便于核对原始内容。
func entryContent(t *testing.T, root, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestDefaultEntryWins 已有默认入口时跳过选择，也不允许手动替换。
func TestDefaultEntryWins(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
	}{
		{"root", map[string]string{"index.html": "default", "other.htm": "other"}},
		{"wrapped", map[string]string{"dist/index.html": "default", "notes.txt": "ignored"}},
		{"metadata", map[string]string{"dist/index.html": "default", "__MACOSX/info": "ignored"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := New(Config{DataDir: t.TempDir(), MaxFiles: 10, MaxBytes: 4096})
			source := zipEntries(t, tc.files)
			root, _, _, err := d.prepareSite(t.Context(), "site.zip", "", bytes.NewReader(source))
			if err != nil || entryContent(t, root, "index.html") != "default" {
				t.Fatal("lost default entry", err)
			}
			_, _, _, err = d.prepareSite(t.Context(), "site.zip", "other.htm", bytes.NewReader(source))
			if !errors.Is(err, project.ErrInvalidArchive) {
				t.Fatal("default entry was overridden", err)
			}
		})
	}
}

// TestEntryCandidates 仅允许本次解压产生的完整候选路径，包含外层包装名。
func TestEntryCandidates(t *testing.T) {
	dir := t.TempDir()
	d := New(Config{DataDir: dir, MaxFiles: 30, MaxBytes: 8192})
	source := zipEntries(t, map[string]string{
		"dist/主页.htm": "new home", "dist/子目录/关于.HTML": "about", "dist/资源.css": "body{}",
		"dist/.private/a.html": "hidden", "dist/.hidden.html": "hidden", "dist/empty.htm": "",
		"dist/api/test.htm": "reserved", "dist/sites/test.htm": "reserved", "__MACOSX/metadata.htm": "hidden",
	})
	archive, release := filepath.Join(dir, "site.zip"), filepath.Join(dir, "release")
	if err := os.WriteFile(archive, source, 0600); err != nil {
		t.Fatal(err)
	}
	if err := extractZip(archive, release, d.config.MaxFiles, d.config.MaxBytes); err != nil {
		t.Fatal(err)
	}
	_, err := d.prepareEntry(t.Context(), release, "")
	var required *project.EntryRequiredError
	if !errors.As(err, &required) || !slices.Equal(required.Entries, []string{"dist/主页.htm", "dist/子目录/关于.HTML"}) {
		t.Fatalf("unexpected candidates: %#v (%v)", required, err)
	}
	for _, invalid := range []string{
		"主页.htm", "关于.HTML", "../主页.htm", "/dist/主页.htm", "dist/../dist/主页.htm", "dist/./主页.htm",
		`dist\主页.htm`, "dist/.private/a.html", "dist/.hidden.html", "dist/资源.css", "dist/empty.htm",
		"dist/api/test.htm", "dist/sites/test.htm", "__MACOSX/metadata.htm", "dist/子目录/关于.html",
	} {
		if _, err := d.prepareEntry(t.Context(), release, invalid); !errors.Is(err, project.ErrInvalidArchive) {
			t.Errorf("invalid selection accepted: %q (%v)", invalid, err)
		}
	}
	root, err := d.prepareEntry(t.Context(), release, "dist/主页.htm")
	if err != nil || root != filepath.Join(release, "dist") {
		t.Fatal("wrong site root", root, err)
	}
	if entryContent(t, root, "index.html") != "new home" || entryContent(t, root, "主页.htm") != "new home" ||
		entryContent(t, root, "子目录/关于.HTML") != "about" || entryContent(t, root, "资源.css") != "body{}" {
		t.Fatal("original content or hierarchy changed")
	}
}

// TestDraftEntryRetry 取消后使用同一编号再选首页，不改动当前版、上一版和原草稿。
func TestDraftEntryRetry(t *testing.T) {
	d := New(Config{DataDir: t.TempDir(), MaxFiles: 10, MaxBytes: 4096})
	const oldID = "dep-95d8840a-27a1-42c9-a3a2-7686e9770874"
	const newID = "dep-a91d4a0d-1470-4392-902f-9917bd4c16d1"
	r := d.revision("demo")
	retained := map[string]string{r.current: "published", r.previous: "previous", filepath.Join(r.drafts, oldID): "old draft"}
	for dir, content := range retained {
		putRelease(t, dir, content)
	}
	source := zipEntries(t, map[string]string{"首页.html": "new draft"})
	prepare := func(ctx context.Context, selected string) error {
		_, err := d.PrepareDraft(ctx, "demo", newID, "site.zip", selected, bytes.NewReader(source))
		return err
	}
	var required *project.EntryRequiredError
	if err := prepare(t.Context(), ""); !errors.As(err, &required) || !slices.Equal(required.Entries, []string{"首页.html"}) {
		t.Fatal("single candidate must still require selection", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := prepare(ctx, "首页.html"); !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation lost", err)
	}
	newDraft := filepath.Join(r.drafts, newID)
	if _, err := os.Stat(newDraft); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("partial new draft exists", err)
	}
	if err := prepare(t.Context(), "首页.html"); err != nil || entryContent(t, newDraft, "index.html") != "new draft" {
		t.Fatal("failed to retry draft", err)
	}
	for dir, content := range retained {
		if entryContent(t, dir, "index.html") != content {
			t.Fatal("existing version changed", dir)
		}
	}
}

// TestNestedEntryRedirect 验证只剥一层包装，保留相对资源、查询参数和哈希路由。
func TestNestedEntryRedirect(t *testing.T) {
	const page = "页面 & 1/子目录/主页 100%#+'中.htm"
	for _, tc := range []struct{ name, prefix, sibling string }{
		{"single-wrapper", "dist/", "__MACOSX/info"},
		{"multiple-directories", "", "assets/app.js"},
		{"visible-root-file", "", "readme.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := New(Config{DataDir: t.TempDir(), MaxFiles: 20, MaxBytes: 8192})
			selected := tc.prefix + page
			source := zipEntries(t, map[string]string{
				selected: `<img src="./图片.png">`, tc.prefix + "页面 & 1/子目录/图片.png": "image", tc.sibling: "sibling",
			})
			root, _, stats, err := d.prepareSite(t.Context(), "site.zip", selected, bytes.NewReader(source))
			if err != nil {
				t.Fatal(err)
			}
			if entryContent(t, root, page) != `<img src="./图片.png">` || entryContent(t, root, "页面 & 1/子目录/图片.png") != "image" {
				t.Fatal("relative assets changed")
			}
			if tc.prefix == "" && entryContent(t, root, tc.sibling) != "sibling" {
				t.Fatal("visible sibling dropped")
			}
			body := entryContent(t, root, "index.html")
			_, expr, ok := strings.Cut(body, "<script>location.replace(")
			raw, _, end := strings.Cut(expr, "+location.search+location.hash)</script>")
			var target string
			if !ok || !end || json.Unmarshal([]byte(raw), &target) != nil {
				t.Fatal("invalid redirect or query/hash handling")
			}
			u, err := url.Parse(target)
			if err != nil || u.Host != "" || u.Scheme != "" || u.RawQuery != "" || u.Fragment != "" || u.Path != "/"+page {
				t.Fatal("unsafe redirect", target, err)
			}
			if !strings.Contains(body, `href="`+html.EscapeString(target)+`"`) {
				t.Fatal("missing escaped fallback")
			}
			d.config.MaxBytes = stats.Bytes - 1
			if _, _, _, err := d.prepareSite(t.Context(), "site.zip", selected, bytes.NewReader(source)); !errors.Is(err, project.ErrInvalidArchive) {
				t.Fatal("redirect bytes omitted from limit", err)
			}
		})
	}
}

// TestEntryRedirectEscaping 直接覆盖 Windows 文件名无法包含的标签、引号和问号。
func TestEntryRedirectEscaping(t *testing.T) {
	root := t.TempDir()
	name := `folder/</script><script>alert(1)</script>"?#.htm`
	if err := writeEntryRedirect(root, name, 8192); err != nil {
		t.Fatal(err)
	}
	body := entryContent(t, root, "index.html")
	if strings.Count(body, "<script>") != 1 || strings.Count(body, "</script>") != 1 ||
		!strings.Contains(body, "%3C") || !strings.Contains(body, "%3F%23") {
		t.Fatal("unescaped redirect content")
	}
}

// TestEntryLimits 自动识别不占额外空间，复制的首页和隐藏文件均计入限额。
func TestEntryLimits(t *testing.T) {
	for _, tc := range []struct {
		name     string
		files    map[string]string
		entry    string
		maxFiles int
		maxBytes int64
		ok       bool
	}{
		{"default-exact", map[string]string{"index.html": "ab"}, "", 1, 2, true},
		{"copy-exact", map[string]string{"a.htm": "ab"}, "a.htm", 2, 4, true},
		{"copy-count", map[string]string{"a.htm": "ab"}, "a.htm", 1, 20, false},
		{"copy-bytes", map[string]string{"a.htm": "ab"}, "a.htm", 2, 3, false},
		{"hidden-count", map[string]string{"a.htm": "ab", ".hidden": "x"}, "a.htm", 2, 20, false},
		{"hidden-bytes", map[string]string{"a.htm": "ab", ".hidden": "x"}, "a.htm", 3, 4, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := New(Config{DataDir: t.TempDir(), MaxFiles: tc.maxFiles, MaxBytes: tc.maxBytes})
			source := zipEntries(t, tc.files)
			_, _, stats, err := d.prepareSite(t.Context(), "site.zip", tc.entry, bytes.NewReader(source))
			if tc.ok {
				if err != nil || stats.Count != tc.maxFiles || stats.Bytes != tc.maxBytes {
					t.Fatal("exact limit rejected", stats, err)
				}
			} else if !errors.Is(err, project.ErrInvalidArchive) {
				t.Fatal("limit not enforced", err)
			}
		})
	}
}

// TestNoEntryDoesNotExposeFiles 无候选时不返回其他文件名或选择提示。
func TestNoEntryDoesNotExposeFiles(t *testing.T) {
	d := New(Config{DataDir: t.TempDir(), MaxFiles: 20, MaxBytes: 4096})
	source := zipEntries(t, map[string]string{
		"private-report.txt": "text", ".internal/private-report.html": "hidden",
		"__MACOSX/private-report.htm": "metadata", "empty.html": "",
	})
	_, _, _, err := d.prepareSite(t.Context(), "site.zip", "", bytes.NewReader(source))
	var required *project.EntryRequiredError
	if !errors.Is(err, project.ErrInvalidArchive) || errors.As(err, &required) || strings.Contains(err.Error(), "private-report") {
		t.Fatal("unexpected missing-entry response", err)
	}
}

// TestRARExtractedEntry 在真实 RAR 解压目录内更名默认入口，验证共用的候选和复制流程。
func TestRARExtractedEntry(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "release")
	if err := extractRAR(filepath.Join("testdata", "site-v5.rar"), out, 5000, 200<<20); err != nil {
		t.Fatal(err)
	}
	root, err := detectSiteRoot(out)
	if err != nil || root == "" {
		t.Fatal("missing RAR fixture root", err)
	}
	original := entryContent(t, root, "index.html")
	if err := os.Rename(filepath.Join(root, "index.html"), filepath.Join(root, "主页.htm")); err != nil {
		t.Fatal(err)
	}
	d := New(Config{DataDir: dir, MaxFiles: 5000, MaxBytes: 200 << 20})
	_, err = d.prepareEntry(t.Context(), root, "")
	var required *project.EntryRequiredError
	if !errors.As(err, &required) || !slices.Contains(required.Entries, "主页.htm") {
		t.Fatal("missing RAR entry candidate", err)
	}
	selected, err := d.prepareEntry(t.Context(), root, "主页.htm")
	if err != nil || entryContent(t, selected, "index.html") != original || entryContent(t, selected, "主页.htm") != original {
		t.Fatal("RAR entry copy failed", err)
	}
}
