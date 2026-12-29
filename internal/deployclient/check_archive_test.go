package deployclient

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"
)

type checkTarItem struct {
	name string
	data []byte
}

// checkTarBytes 在内存中按给定顺序生成 tar，可构造重复项和缺失引用。
func checkTarBytes(t *testing.T, items ...checkTarItem) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, item := range items {
		if err := w.WriteHeader(&tar.Header{Name: item.name, Size: int64(len(item.data)), Mode: 0600}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(item.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// checkGzipBytes 生成新版 docker save 使用的 gzip 层。
func checkGzipBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// checkImageParts 构造经典或 OCI 路径的单镜像，配置在清单之前且附带不得回显的字段。
func checkImageParts(t *testing.T, oci bool, arch, settings string) ([]checkTarItem, int64) {
	t.Helper()
	layer := checkTarBytes(t, checkTarItem{"demo", []byte("private-sentinel")})
	size := int64(len(layer))
	config := []byte(fmt.Sprintf(`{"os":"linux","architecture":%q,"rootfs":{"type":"layers","diff_ids":["sha256:%x"]},"config":%s,"history":[{"created_by":"private-sentinel"}]}`, arch, sha256.Sum256(layer), settings))
	configPath, layerPath := "config.json", "demo/layer.tar"
	if oci {
		layer = checkGzipBytes(t, layer)
		configPath = fmt.Sprintf("blobs/sha256/%x", sha256.Sum256(config))
		layerPath = fmt.Sprintf("blobs/sha256/%x", sha256.Sum256(layer))
	}
	manifest := []byte(fmt.Sprintf(`[{"Config":%q,"Layers":[%q],"RepoTags":["private-sentinel:v1","demo:v2"]}]`, configPath, layerPath))
	return []checkTarItem{{configPath, config}, {layerPath, layer}, {"manifest.json", manifest}, {"index.json", []byte("private-sentinel")}}, size
}

// TestCheckRejectsAmbiguousArchive 拒绝危险路径、不唯一的引用、超限 JSON 和不完整的外层 tar。
func TestCheckRejectsAmbiguousArchive(t *testing.T) {
	for _, kind := range []string{
		"duplicate", "alias", "traversal", "absolute", "missing-config", "missing-layer", "layer-alias", "multi", "no-manifest",
		"repeat-key", "repeat-setting", "oversize", "nested", "missing-rootfs", "mismatch", "link", "bad-gzip", "checksum", "truncated", "trailing", "concatenated",
	} {
		t.Run(kind, func(t *testing.T) {
			items, _ := checkImageParts(t, kind == "bad-gzip", "amd64", `{}`)
			switch kind {
			case "duplicate":
				items = append(items, items[2])
			case "alias":
				items = append(items, checkTarItem{"./config.json", items[0].data})
			case "traversal":
				items[3].name = "../config.json"
			case "absolute":
				items[3].name = "/outside"
			case "missing-config":
				items[0].name = "elsewhere.json"
			case "missing-layer":
				items[1].name = "elsewhere.tar"
			case "layer-alias":
				items[2].data = []byte(`[{"Config":"config.json","Layers":["demo/layer.tar","demo/layer.tar"]}]`)
			case "multi":
				items[2].data = []byte(`[{},{}]`)
			case "no-manifest":
				items[2].name = "nested/manifest.json"
			case "repeat-key":
				items[2].data = []byte(`[{"config":"other.json","Config":"config.json","Layers":["demo/layer.tar"]}]`)
			case "repeat-setting":
				items[0].data = bytes.Replace(items[0].data, []byte(`"architecture":"amd64"`), []byte(`"architecture":"arm64","architecture":"amd64"`), 1)
			case "oversize":
				items[0].data = append(items[0].data, bytes.Repeat([]byte(" "), checkJSONLimit)...)
			case "nested":
				items[0].data = bytes.Replace(items[0].data, []byte(`"config":{}`), []byte(`"other":`+strings.Repeat("[", 70)+strings.Repeat("]", 70)), 1)
			case "missing-rootfs":
				items[0].data = []byte(`{"os":"linux","architecture":"amd64"}`)
			case "mismatch":
				items[0].data = []byte(`{"os":"linux","architecture":"amd64","rootfs":{"type":"layers","diff_ids":[]}}`)
			case "bad-gzip":
				items[1].data = items[1].data[:len(items[1].data)-2]
			}
			raw := checkTarBytes(t, items...)
			switch kind {
			case "link":
				var buf bytes.Buffer
				w := tar.NewWriter(&buf)
				if err := w.WriteHeader(&tar.Header{Name: "extra", Typeflag: tar.TypeSymlink, Linkname: "config.json"}); err != nil {
					t.Fatal(err)
				}
				raw = append(buf.Bytes(), raw...)
			case "checksum":
				raw[0] ^= 1
			case "truncated":
				raw = raw[:len(raw)-512]
			case "trailing":
				raw = append(raw, bytes.Repeat([]byte{1}, 512)...)
			case "concatenated":
				raw = append(raw, raw...)
			}
			if _, err := inspectCheckArchive(context.Background(), bytes.NewReader(raw), int64(len(raw))); err == nil {
				t.Fatal("accepted ambiguous archive")
			}
		})
	}
}

// TestCheckArchiveBoundaries 检查空层镜像、归档字节上限、外层条目上限和取消行为。
func TestCheckArchiveBoundaries(t *testing.T) {
	path := "blobs/sha256/" + strings.Repeat("a", 64)
	items := []checkTarItem{
		{path, []byte(`{"os":"linux","architecture":"amd64","rootfs":{"type":"layers","diff_ids":[]},"config":{"Volumes":{"/db":{}}}}`)},
		{"manifest.json", []byte(`[{"Config":"` + path + `","Layers":[]}]`)},
	}
	data := checkTarBytes(t, items...)
	ctx := context.Background()
	image, err := inspectCheckArchive(ctx, bytes.NewReader(data), int64(len(data)))
	if err != nil || image.SizeBytes != 0 || len(image.Volumes) != 1 || image.Volumes[0] != "/db" {
		t.Fatal(image, err)
	}
	if _, err := indexCheckArchive(ctx, nil, maxAppImageBytes+512); !errors.Is(err, errCheckArchive) {
		t.Fatal("archive size", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := inspectCheckArchive(canceled, bytes.NewReader(data), int64(len(data))); !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation", err)
	}
	for len(items) < 1024 {
		items = append(items, checkTarItem{fmt.Sprintf("extra/%d", len(items)), nil})
	}
	data = checkTarBytes(t, items...)
	if _, err := inspectCheckArchive(ctx, bytes.NewReader(data), int64(len(data))); !errors.Is(err, errCheckArchive) {
		t.Fatal("entry count", err)
	}
}

// TestCheckEmptyRootFS 空层镜像仍需有效的 rootfs，允许导出器把空数组写为 null。
func TestCheckEmptyRootFS(t *testing.T) {
	for _, root := range []string{"", `,"rootfs":null`, `,"rootfs":{"type":"other"}`, `,"rootfs":{"type":"layers","diff_ids":null}`} {
		data := checkTarBytes(t,
			checkTarItem{"manifest.json", []byte(`[{"Config":"config.json","Layers":null}]`)},
			checkTarItem{"config.json", []byte(`{"os":"linux","architecture":"amd64"` + root + `}`)},
		)
		_, err := inspectCheckArchive(context.Background(), bytes.NewReader(data), int64(len(data)))
		if (err == nil) != strings.Contains(root, `"layers"`) {
			t.Fatalf("unexpected empty rootfs result: %s %v", root, err)
		}
	}
}

// TestCheckRepeatedOCIBlob 同一 blob 可以被多个层引用，每层都计入预算且必须声明相同摘要。
func TestCheckRepeatedOCIBlob(t *testing.T) {
	items, size := checkImageParts(t, true, "amd64", `{}`)
	layers := fmt.Sprintf(`[%q,%q]`, items[1].name, items[1].name)
	items[2].data = []byte(fmt.Sprintf(`[{"Config":%q,"Layers":%s}]`, items[0].name, layers))
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(checkTarBytes(t, checkTarItem{"demo", []byte("private-sentinel")})))
	items[0].data = bytes.Replace(items[0].data, []byte(digest), []byte(digest+`","`+digest), 1)
	data := checkTarBytes(t, items...)
	image, err := inspectCheckArchive(context.Background(), bytes.NewReader(data), int64(len(data)))
	if err != nil || image.SizeBytes != 2*size {
		t.Fatal("repeated layer", image, err)
	}
	items[0].data = bytes.Replace(items[0].data, []byte(digest), []byte("sha256:"+strings.Repeat("0", 64)), 1)
	data = checkTarBytes(t, items...)
	if _, err := inspectCheckArchive(context.Background(), bytes.NewReader(data), int64(len(data))); !errors.Is(err, errCheckLayer) {
		t.Fatal("conflicting layer digests", err)
	}
}

// TestCheckLayerBudget 用小预算覆盖跨层累计、压缩尾部、逻辑大小和大文件跳读。
func TestCheckLayerBudget(t *testing.T) {
	ctx := context.Background()
	content := bytes.Repeat([]byte("a"), (2<<20)+513)
	plain := checkTarBytes(t, checkTarItem{"large", content}, checkTarItem{"empty", nil})
	compressed := checkGzipBytes(t, plain)
	n, logical := int64(len(plain)), int64(len(content))
	for _, tc := range []struct {
		name   string
		data   []byte
		budget layerBudget
		want   error
	}{
		{"plain", plain, layerBudget{n, logical, 2}, nil},
		{"gzip", compressed, layerBudget{n, logical, 2}, nil},
		{"logical", compressed, layerBudget{n, logical - 1, 2}, errCheckSize},
		{"files", plain, layerBudget{n, logical, 1}, errCheckLayer},
		{"plain-limit", plain, layerBudget{n - 1, logical, 2}, errCheckSize},
		{"gzip-limit", compressed, layerBudget{n - 1, logical, 2}, errCheckSize},
		{"gzip-tail", append(bytes.Clone(compressed), compressed...), layerBudget{n, logical, 2}, errCheckSize},
	} {
		b := tc.budget
		err := b.measure(ctx, bytes.NewReader(tc.data), checkPart{size: int64(len(tc.data))})
		if !errors.Is(err, tc.want) || err == nil && b != (layerBudget{}) {
			t.Errorf("%s: %v, remaining %+v", tc.name, err, b)
		}
	}
	budget := layerBudget{2*n - 1, 2 * logical, 4}
	if err := budget.measure(ctx, bytes.NewReader(plain), checkPart{size: n}); err != nil {
		t.Fatal(err)
	}
	if err := budget.measure(ctx, bytes.NewReader(compressed), checkPart{size: int64(len(compressed))}); !errors.Is(err, errCheckSize) {
		t.Fatal("cross-layer budget", err)
	}
}
