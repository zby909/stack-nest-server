package deployclient

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"io"
)

// layerBudget 各层共用 Runner 的解压字节、文件逻辑大小和条目数上限。
type layerBudget struct {
	bytes   int64
	logical int64
	files   int
}

// measure 普通层按成员大小计量，gzip 层有界流式计量，不信任压缩尾部的长度字段。
func (b *layerBudget) measure(ctx context.Context, src io.ReaderAt, part checkPart) error {
	raw := io.NewSectionReader(src, part.offset, part.size)
	var magic [2]byte
	if _, err := raw.ReadAt(magic[:], 0); err != nil {
		return errCheckLayer
	}
	if magic != [2]byte{0x1f, 0x8b} {
		if part.size > b.bytes {
			return errCheckSize
		}
		if part.size < checkBlockSize {
			return errCheckLayer
		}
		b.bytes -= part.size
		return b.scan(ctx, raw)
	}
	gz, err := gzip.NewReader(checkLayerReader{ctx, raw})
	if err != nil {
		return errCheckLayer
	}
	defer gz.Close()
	stream := &io.LimitedReader{R: checkLayerReader{ctx, gz}, N: b.bytes + 1}
	err = b.scan(ctx, stream)
	if err == nil {
		// tar 结束块之后的压缩数据也要计入预算，并读至 gzip 校验结束。
		_, err = io.Copy(io.Discard, stream)
	}
	if stream.N == 0 || err == errCheckSize {
		return errCheckSize
	}
	if err != nil || b.bytes+1-stream.N < checkBlockSize {
		return errCheckLayer
	}
	b.bytes = stream.N - 1
	return nil
}

// scan 只读取层内文件头和大小。可定位的普通层跳过文件内容，压缩层流式丢弃内容。
func (b *layerBudget) scan(ctx context.Context, src io.Reader) error {
	limited := &io.LimitedReader{R: src}
	var input io.Reader = limited
	seeker, plain := src.(io.Seeker)
	if plain {
		// 保留 Seek 供 tar.Reader.Next 跳过上一条目的文件体。
		input = struct {
			io.Reader
			io.Seeker
		}{limited, seeker}
	}
	r := tar.NewReader(input)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		// 每次读取头部另设上限，包含 PAX 和稀疏文件的扩展记录。
		limited.N = 2 << 20
		h, err := r.Next()
		if limited.N == 0 {
			return errCheckLayer
		}
		if err == io.EOF {
			return nil
		}
		if err != nil || b.files == 0 || h.Size < 0 {
			return errCheckLayer
		}
		if h.Size > b.logical {
			return errCheckSize
		}
		b.files--
		b.logical -= h.Size
		if !plain {
			limited.N = h.Size
			if _, err := io.Copy(io.Discard, r); err != nil {
				return errCheckLayer
			}
		}
	}
}

type checkLayerReader struct {
	ctx context.Context
	io.Reader
}

// Read 在处理大压缩层时及时响应客户端取消。
func (r checkLayerReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}
