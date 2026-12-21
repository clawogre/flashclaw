package tracing

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"go.uber.org/zap"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"flashclaw/internal/diskfifo"
)

func openTraceSpool(workspace, dataDir string, logger *zap.Logger) (*diskfifo.Queue, func(), error) {
	parent := dataDir
	if parent == "" {
		parent = workspace
	}
	if parent == "" {
		return nil, nil, errors.New("trace spool requires a state directory")
	}
	parent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return nil, nil, errors.New("resolve trace spool parent")
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return nil, nil, errors.New("open trace spool parent")
	}
	defer root.Close()
	data := root
	if dataDir == "" {
		if err := root.Mkdir("data", 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, nil, errors.New("create trace data directory")
		}
		handle, err := root.OpenFile("data", syscall.O_DIRECTORY|syscall.O_NOFOLLOW|os.O_RDONLY, 0)
		if err != nil {
			return nil, nil, errors.New("open trace data directory")
		}
		defer handle.Close()
		data, err = root.OpenRoot("data")
		if err != nil {
			return nil, nil, errors.New("anchor trace data directory")
		}
		defer data.Close()
		info, statErr := handle.Stat()
		actual, rootErr := data.Stat(".")
		if statErr != nil || rootErr != nil || !os.SameFile(info, actual) {
			return nil, nil, errors.New("detected replacement of trace data directory")
		}
	}
	const queueName = "trace-export"
	fifo, err := diskfifo.Open(data, queueName, diskfifo.Config{
		MaxBytesPerFile: 1 << 30, MinMessage: 1, MaxMessage: maxExportBytes,
		SyncEvery: 1, SyncTimeout: time.Second,
	}, diskfifo.DiagnosticLogger(logger, queueName))
	if err != nil {
		return nil, nil, err
	}
	return fifo, func() {
		if fifo.Close() != nil {
			logger.Error("trace disk queue close failed")
		}
	}, nil
}

func uploadOTLP(ctx context.Context, client *http.Client, endpoint string, headers http.Header, row []byte) error {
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
	req.Header = headers.Clone()
	req.Header.Set("User-Agent", "OTel OTLP Exporter Go/"+otlptrace.Version())
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("Content-Encoding", "gzip")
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
	return checkExportResponse(resp.Header.Get("Content-Type"), body)
}

// An HTTP gateway may wrap the binary acknowledgement in a JSON string,
// without changing its upstream content type. Always check partial success.
func checkExportResponse(header string, body []byte) error {
	contentType, _, _ := mime.ParseMediaType(header)
	var result collector.ExportTraceServiceResponse
	var err error
	// Prefer the wrapper only when it consists of one unambiguous body field.
	// In particular, never discard an outer partialSuccess response.
	wrapped := false
	if bytes.HasPrefix(bytes.TrimSpace(body), []byte("{")) {
		var obj map[string]json.RawMessage
		if json.Unmarshal(body, &obj) == nil {
			if raw, ok := obj["body"]; ok {
				var wire *string
				if len(obj) != 1 || json.Unmarshal(raw, &wire) != nil || wire == nil {
					return errors.New("invalid trace acknowledgement wrapper")
				}
				body, wrapped = []byte(*wire), true
			}
		}
	}
	if !wrapped && contentType == "application/json" {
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
