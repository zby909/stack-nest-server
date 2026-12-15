package dockerrunner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"stacknest/server/internal/containerapp"
)

type tarItem struct {
	name string
	data []byte
}

// archiveFixture 生成内存 tar，允许故意重复文件名以检查拒绝路径。
func archiveFixture(t *testing.T, entries ...tarItem) []byte {
	t.Helper()
	var out bytes.Buffer
	w := tar.NewWriter(&out)
	for _, entry := range entries {
		if err := w.WriteHeader(&tar.Header{Name: entry.name, Size: int64(len(entry.data)), Mode: 0600}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(entry.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// imageFixture 构造含原始仓库标签与无关索引的经典或压缩层镜像。
func imageFixture(t *testing.T, compressed bool) []tarItem {
	layer := archiveFixture(t, tarItem{"demo", []byte("demo")})
	cfg := []byte(fmt.Sprintf(`{"os":"linux","architecture":"amd64","rootfs":{"type":"layers","diff_ids":["sha256:%x"]}}`, sha256.Sum256(layer)))
	if compressed {
		var buf bytes.Buffer
		w := gzip.NewWriter(&buf)
		if _, err := w.Write(layer); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		layer = buf.Bytes()
	}
	return []tarItem{{"manifest.json", []byte(`[{"Config":"config.json","RepoTags":["postgres:latest","private/image:v1"],"Layers":["blobs/sha256/layer"]}]`)}, {"config.json", cfg}, {"blobs/sha256/layer", layer}, {"repositories", []byte("unsafe")}, {"index.json", []byte("ignored")}}
}

// TestArchiveRewrite 验证内部标签唯一、原标签和附加索引不透传，且输出层内容不变。
func TestArchiveRewrite(t *testing.T) {
	r := Runner{}
	ctx := context.Background()
	for _, compressed := range []bool{false, true} {
		raw := archiveFixture(t, imageFixture(t, compressed)...)
		image, err := r.readSavedImage(ctx, bytes.NewReader(raw), int64(len(raw)), containerapp.Spec{})
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if e := image.write(ctx, &out, "isolated:local", nil); e != nil {
			t.Fatal(e)
		}
		input := bytes.NewReader(out.Bytes())
		entries, err := archiveIndex(ctx, input, input.Size())
		if err != nil || len(entries) != 3 {
			t.Fatal(entries, err)
		}
		meta, _ := entries["manifest.json"].metadata(input)
		var manifest []archiveManifest
		if json.Unmarshal(meta, &manifest) != nil || len(manifest) != 1 || len(manifest[0].RepoTags) != 1 || manifest[0].RepoTags[0] != "isolated:local" {
			t.Fatalf("bad tags: %s", meta)
		}
		again, err := r.readSavedImage(ctx, input, input.Size(), containerapp.Spec{})
		if err != nil || again.id != image.id {
			t.Fatal("round trip", err)
		}
	}
}

// TestInvalidArchiveRejectsBeforeLoad 损坏、重复、多镜像和不支持的平台在导入前被拒绝。
func TestInvalidArchiveRejectsBeforeLoad(t *testing.T) {
	r := Runner{}
	for _, kind := range []string{"digest", "duplicate", "traversal", "multi", "platform", "export", "volume", "invalid-config"} {
		parts := imageFixture(t, false)
		switch kind {
		case "digest":
			parts[2].data[512] ^= 1
		case "duplicate":
			parts = append(parts, parts[1])
		case "traversal":
			parts = append(parts, tarItem{"../outside", nil})
		case "multi":
			parts[0].data = []byte(`[{},{}]`)
		case "platform":
			parts[1].data = bytes.ReplaceAll(parts[1].data, []byte("amd64"), []byte("arm64"))
		case "export":
			parts = parts[1:]
		case "volume":
			parts[1].data = bytes.ReplaceAll(parts[1].data, []byte(`"os":`), []byte(`"config":{"Volumes":{"/extra":{}}},"os":`))
		case "invalid-config":
			parts[1].data = []byte("bad")
		}
		data := archiveFixture(t, parts...)
		if _, err := r.readSavedImage(context.Background(), bytes.NewReader(data), int64(len(data)), containerapp.Spec{}); err == nil {
			t.Fatal(kind)
		}
	}
	if _, err := archiveIndex(context.Background(), nil, containerapp.MaxImageBytes+1); !errors.Is(err, errImageLimit) {
		t.Fatal(err)
	}
}

// TestLoadResponseError Docker 在成功 HTTP 状态中也能返回错误，不泄露镜像信息且不视作成功。
func TestLoadResponseError(t *testing.T) {
	raw := archiveFixture(t, imageFixture(t, true)...)
	r := Runner{engine: &Engine{client: &http.Client{Transport: pullTransport(func(req *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(req.URL.Path, "/images/load") || req.Header.Get("Content-Type") != "application/x-tar" {
			t.Fatal(req.URL, req.Header)
		}
		_, err := io.Copy(io.Discard, req.Body)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"errorDetail":{"message":"hidden"}}`))}, nil
	})}}}
	ctx := context.Background()
	image, err := r.readSavedImage(ctx, bytes.NewReader(raw), int64(len(raw)), containerapp.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	if err = r.sendArchive(ctx, image, "demo:local"); err != errImport {
		t.Fatal(err)
	}
}
