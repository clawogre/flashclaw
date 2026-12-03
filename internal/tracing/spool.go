package tracing

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"time"

	"github.com/nsqio/go-diskqueue"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"go.uber.org/zap"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"git.wolfogre.com/clawogre/flashclaw/internal/diskfifo"
)

func openTraceSpool(workspace, dataDir string, logger *zap.Logger) (_ *diskfifo.Queue, _ func(), err error) {
	parent := dataDir
	if parent == "" {
		parent = workspace
	}
	if parent == "" {
		return nil, nil, errors.New("trace spool requires a state directory")
	}
	parent, err = filepath.EvalSymlinks(parent)
	if err != nil {
		return nil, nil, errors.New("resolve Langfuse spool parent")
	}
	dir := filepath.Join(parent, ".flashclaw-langfuse")
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, nil, errors.New("create Langfuse spool directory")
	}
	handle, err := os.OpenFile(dir, syscall.O_DIRECTORY|syscall.O_NOFOLLOW|os.O_RDONLY, 0)
	if err != nil {
		return nil, nil, errors.New("open Langfuse spool directory")
	}
	defer func() {
		if err != nil {
			_ = handle.Close()
		}
	}()
	info, err := handle.Stat()
	if err != nil || !privateDirectory(info) {
		return nil, nil, errors.New("trace spool directory must be private")
	}
	if err := syscall.Flock(int(handle.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, nil, errors.New("lock Langfuse spool directory")
	}
	entries, err := handle.Readdir(-1)
	if err != nil {
		return nil, nil, errors.New("list Langfuse spool directory")
	}
	for _, entry := range entries {
		stat, ok := entry.Sys().(*syscall.Stat_t)
		if !entry.Mode().IsRegular() || entry.Mode().Perm() != 0600 || !ok || stat.Nlink != 1 || int(stat.Uid) != os.Geteuid() {
			return nil, nil, errors.New("invalid Langfuse spool file")
		}
	}
	if runtime.GOOS == "linux" {
		// diskqueue takes a path. Anchor its opens to the locked directory
		// so replacing a component of the original path cannot redirect writes.
		dir = "/proc/self/fd/" + strconv.FormatUint(uint64(handle.Fd()), 10)
		anchored, statErr := os.Stat(dir)
		if statErr != nil || !os.SameFile(info, anchored) {
			return nil, nil, errors.New("resolve locked Langfuse spool directory")
		}
	}
	fifo := diskfifo.Open(dir, "observations", diskfifo.Config{
		MaxBytesPerFile: maxExportBytes, MinMessage: 1, MaxMessage: maxExportBytes,
		SyncEvery: 1, SyncTimeout: time.Second,
	}, func(level diskqueue.LogLevel, _ string, _ ...any) {
		if level >= diskqueue.WARN {
			logger.Error("Langfuse disk queue error", zap.String("level", level.String()))
		}
	})
	return fifo, func() {
		if fifo.Close() != nil {
			logger.Error("Langfuse disk queue close failed")
		}
		_ = handle.Close()
	}, nil
}

func uploadOTLP(ctx context.Context, client *http.Client, endpoint, auth string, row []byte) error {
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	_, writeErr := writer.Write(row)
	if err := errors.Join(writeErr, writer.Close()); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &compressed)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "OTel OTLP Exporter Go/"+otlptrace.Version())
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Authorization", "Basic "+auth)
	req.Header.Set("X-Langfuse-Ingestion-Version", "4")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusRequestEntityTooLarge {
		return errRawTraceFieldTooLarge
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return errors.New("trace upload HTTP failure")
	}
	const maxResponse = 64 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return err
	}
	if len(body) == 0 {
		return nil
	}
	if len(body) > maxResponse {
		return errors.New("trace upload response too large")
	}
	var result collector.ExportTraceServiceResponse
	contentType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if contentType == "application/json" {
		err = (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(body, &result)
	} else {
		err = proto.Unmarshal(body, &result)
	}
	if err != nil {
		return err
	}
	if result.GetPartialSuccess().GetRejectedSpans() != 0 {
		return errors.New("trace upload rejected observation")
	}
	return nil
}
