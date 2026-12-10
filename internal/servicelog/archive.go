package servicelog

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"
)

func (d *Daily) maintain(ctx context.Context, now time.Time) {
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		d.archiveError("list", d.dir, err)
		return
	}
	day := midnight(now)
	archiveBefore, deleteBefore := day.AddDate(0, 0, -7), day.AddDate(0, 0, -30)
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		name := entry.Name()
		plain, compressed := strings.CutSuffix(name, ".gz")
		stamp, ok := strings.CutSuffix(plain, ".log")
		if !ok || len(stamp) != len(dateLayout) || !entry.Type().IsRegular() {
			continue
		}
		date, err := time.ParseInLocation(dateLayout, stamp, now.Location())
		if err != nil || date.After(archiveBefore) {
			continue
		}
		path := filepath.Join(d.dir, name)
		switch {
		case !date.After(deleteBefore):
			if err := os.Remove(path); err != nil {
				d.archiveError("delete", path, err)
			}
		case !compressed:
			if err := compressLog(ctx, path); err != nil && ctx.Err() == nil {
				d.archiveError("compress", path, err)
			}
		}
	}
}

func (d *Daily) archiveError(op, path string, err error) {
	d.Logger().Error("Service log maintenance failed; will retry", zap.String("operation", op), zap.String("path", path), zap.Error(err))
}

func compressLog(ctx context.Context, path string) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(path), ".archive-*")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	gz := gzip.NewWriter(out)
	_, copyErr := io.Copy(gz, cancellableReader{ctx, in})
	gzipErr := gz.Close()
	var syncErr error
	if copyErr == nil && gzipErr == nil {
		syncErr = out.Sync()
	}
	closeErr := out.Close()
	for _, writeErr := range []error{copyErr, gzipErr, syncErr, closeErr} {
		if writeErr != nil {
			return writeErr
		}
	}
	if err := os.Rename(out.Name(), path+".gz"); err != nil {
		return fmt.Errorf("publish gzip archive: %w", err)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("remove original after compression: %w", err)
	}
	return nil
}

type cancellableReader struct {
	ctx context.Context
	r   io.Reader
}

func (r cancellableReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
