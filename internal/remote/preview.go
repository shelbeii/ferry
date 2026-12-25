package remote

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/captain/ferry/internal/filetext"
	"github.com/pkg/sftp"
)

const FilePreviewLimit = filetext.Limit

type FilePreview = filetext.Document

// PreviewFile 以登录用户的身份只读预览普通文件（允许指向普通文件的链接）。
func (c *FileClient) PreviewFile(ctx context.Context, p string) (*FilePreview, error) {
	return c.previewFileMode(ctx, p, false)
}

// PreviewFileTail 预览普通文件末尾最多 1 MiB（文件未超过上限时与 PreviewFile 一致）。
func (c *FileClient) PreviewFileTail(ctx context.Context, p string) (*FilePreview, error) {
	return c.previewFileMode(ctx, p, true)
}

func (c *FileClient) previewFileMode(ctx context.Context, p string, tail bool) (*FilePreview, error) {
	if ctx.Err() != nil {
		return nil, ErrCanceled
	}
	s, err := c.sftp(ctx)
	if err != nil {
		return nil, err
	}
	stopScan := c.watchScan(ctx, s)
	defer stopScan()
	target, err := resolveFileTarget(s, p)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ErrCanceled
		}
		return nil, fileErr("读取", p, err)
	}
	return previewFile(ctx, s, p, target, tail)
}

func previewFile(ctx context.Context, s *sftp.Client, p, target string, tail bool) (*FilePreview, error) {
	doc, st, err := readSFTPPreview(ctx, s, p, target, tail)
	if err == nil && doc.Revision != "" {
		doc.Revision = fileRevision(target, doc.Revision, st)
	}
	return doc, err
}

func readSFTPPreview(ctx context.Context, s *sftp.Client, p, target string, tail bool) (*FilePreview, os.FileInfo, error) {
	if ctx.Err() != nil {
		return nil, nil, ErrCanceled
	}
	// 在打开之前排除目录、设备、管道，避免在特殊文件上一直等待读取。
	st, err := s.Stat(target)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ErrCanceled
		}
		return nil, nil, fileErr("读取", p, err)
	}
	if !st.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s：仅支持查看普通文件的内容", p)
	}
	src, err := s.Open(target)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ErrCanceled
		}
		return nil, nil, fileErr("读取", p, err)
	}
	defer src.Close()
	st, err = src.Stat()
	if err == nil && !st.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s：仅支持查看普通文件的内容", p)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ErrCanceled
		}
		return nil, nil, fileErr("读取", p, err)
	}
	csrc := ctxReadSeeker{ctx: ctx, rs: src}
	var out *FilePreview
	if !tail && filetext.ImageExtMime(p) != "" {
		imgDoc, matched, imgErr := filetext.DecodeImage(p, csrc, st.Size())
		if ctx.Err() != nil {
			return nil, nil, ErrCanceled
		}
		if imgErr != nil {
			return nil, nil, fileErr("读取", p, imgErr)
		}
		if matched {
			return imgDoc, st, nil
		}
		if _, err := src.Seek(0, io.SeekStart); err != nil {
			return nil, nil, fileErr("读取", p, err)
		}
	}
	if tail {
		out, err = filetext.DecodeTail(csrc, st.Size())
	} else {
		out, err = readFilePreview(csrc)
	}
	if ctx.Err() != nil {
		return nil, nil, ErrCanceled
	}
	if err != nil {
		return nil, nil, fileErr("读取", p, err)
	}
	out.Path, out.Size = p, st.Size()
	return out, st, nil
}

func readFilePreview(r io.Reader) (*FilePreview, error)           { return filetext.Decode(r) }
func previewText(b []byte, truncated bool) (string, string, bool) { return filetext.Text(b, truncated) }
