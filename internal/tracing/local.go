package tracing

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"
)

const localQueueSize = 32

type localEvent map[string]any

type localSink struct {
	logger *zap.Logger
	events chan localWrite
	done   chan struct{}
	mu     sync.Mutex
	closed bool
}

type localTrace struct {
	sink     *localSink
	id       string
	file     string
	date     string
	location *time.Location
	dropped  bool // Protected by the sink mutex.
	failed   bool // Accessed only by the writer.
}

type localWrite struct {
	trace *localTrace
	event localEvent
	start bool
}

func newLocalSink(temp, workspace, dataDir string, logger *zap.Logger) *localSink {
	s := &localSink{logger: logger, events: make(chan localWrite, localQueueSize), done: make(chan struct{})}
	go s.run(temp, workspace, dataDir)
	return s
}

func (s *localSink) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		close(s.events)
	}
}

func (s *localSink) wait(ctx context.Context) {
	select {
	case <-s.done:
	case <-ctx.Done():
		s.logger.Warn("Local model trace shutdown incomplete")
	}
}

func (s *localSink) start(start time.Time, id string, span trace.SpanContext, kind string) *localTrace {
	traceID := span.TraceID().String()
	// Keep service turn IDs verbatim while preventing paths or oversized names.
	if !validLocalTurnID(id) {
		s.logger.Warn("Local model trace skipped", zap.String("trace_id", traceID), zap.String("reason", "invalid_turn_id"))
		return nil
	}
	t := &localTrace{
		sink: s, id: id, date: start.Format(time.DateOnly), location: start.Location(),
		file: id + "." + traceID + ".jsonl",
	}
	t.emit("turn.start", start, span, localEvent{"name": kind})
	return t
}

func validLocalTurnID(id string) bool {
	const maxTurnIDBytes = 255 - len(".0123456789abcdef0123456789abcdef.jsonl")
	if len(id) == 0 || len(id) > maxTurnIDBytes {
		return false
	}
	for _, c := range id {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

func (t *localTrace) emit(kind string, at time.Time, span trace.SpanContext, event localEvent) {
	s := t.sink
	s.mu.Lock()
	if s.closed || t.dropped {
		s.mu.Unlock()
		return
	}
	event["v"] = 1
	event["type"] = kind
	event["at"] = at.In(t.location)
	event["turn_id"] = t.id
	event["trace_id"] = span.TraceID().String()
	event["span_id"] = span.SpanID().String()
	select {
	case s.events <- localWrite{trace: t, event: event, start: kind == "turn.start"}:
		s.mu.Unlock()
	default:
		t.dropped = true
		s.mu.Unlock()
		s.logger.Warn("Local model trace stopped", zap.String("trace_id", span.TraceID().String()), zap.String("reason", "queue_full"))
	}
}

func (s *localSink) run(temp, workspace, dataDir string) {
	defer close(s.done)
	root, path, err := openLocalRoot(temp, workspace, dataDir)
	if err != nil {
		s.stop()
		s.logger.Warn("Local model trace unavailable", zap.String("directory", path), zap.Error(err))
		for range s.events {
		}
		return
	}
	_ = root.Close()
	s.logger.Info("Local model trace directory", zap.String("directory", path))
	for write := range s.events {
		t := write.trace
		if t.failed {
			continue
		}
		if err := appendLocalEvent(path, write); err != nil {
			t.failed = true
			s.logger.Warn("Local model trace stopped", zap.String("file", filepath.Join(path, t.date, t.file)), zap.Error(err))
		}
	}
}

func canonicalTracePath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

func openLocalRoot(temp, workspace, dataDir string) (*os.File, string, error) {
	path := filepath.Join(temp, "flashclaw-traces")
	work, err := canonicalTracePath(workspace)
	if err != nil {
		return nil, path, errors.New("resolve workspace for local trace identity")
	}
	if dataDir == "" {
		dataDir = filepath.Join(work, "data")
		// The default state directory may never have been created.
		if _, err := os.Lstat(dataDir); errors.Is(err, os.ErrNotExist) {
			dataDir = ""
		}
	}
	data := filepath.Join(work, "data")
	if dataDir != "" {
		data, err = canonicalTracePath(dataDir)
		if err != nil {
			return nil, path, errors.New("resolve data directory for local trace identity")
		}
	}
	instance := fmt.Sprintf("%x", sha256.Sum256([]byte(work+"\x00"+data)))
	temp, err = filepath.Abs(temp)
	if err != nil {
		return nil, path, fmt.Errorf("resolve trace temp directory: %w", err)
	}
	path = filepath.Join(temp, "flashclaw-traces", instance)
	root, err := openLocalInstance(path, true)
	return root, path, err
}

// Reopen from the trusted temp path so deletion cannot leave the writer
// pinned to an old instance. Only a turn's first event can create directories.
func openLocalInstance(path string, create bool) (*os.File, error) {
	parentPath := filepath.Dir(path)
	base, err := openTraceTemp(filepath.Dir(parentPath))
	if err != nil {
		return nil, fmt.Errorf("open trace temp directory: %w", err)
	}
	defer base.Close()
	parent, err := openLocalDirectory(base, filepath.Base(parentPath), true, create)
	if err != nil {
		return nil, fmt.Errorf("open local trace directory: %w", err)
	}
	defer parent.Close()
	root, err := openLocalDirectory(parent, filepath.Base(path), true, create)
	if err != nil {
		return nil, fmt.Errorf("open trace instance directory: %w", err)
	}
	return root, nil
}

// Walk from the filesystem root so no temp path component can redirect a
// privileged service through an untrusted symlink or writable ancestor.
func openTraceTemp(path string) (*os.File, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	root, err := os.Open(string(filepath.Separator))
	if err != nil {
		return nil, err
	}
	for name := range strings.SplitSeq(strings.TrimPrefix(abs, string(filepath.Separator)), string(filepath.Separator)) {
		if name == "" {
			continue
		}
		next, err := openLocalDirectory(root, name, false, false)
		_ = root.Close()
		if err != nil {
			return nil, err
		}
		root = next
	}
	return root, nil
}

func openLocalDirectory(parent *os.File, name string, private, create bool) (*os.File, error) {
	if create {
		if err := unix.Mkdirat(int(parent.Fd()), name, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	dir, err := openLocalAt(parent, name, unix.O_DIRECTORY|os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	info, err := dir.Stat()
	if err != nil {
		_ = dir.Close()
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		_ = dir.Close()
		return nil, errors.New("cannot verify trace directory owner")
	}
	owner := int(stat.Uid)
	mode := info.Mode()
	if private {
		if owner != os.Geteuid() || mode.Perm() != 0700 {
			_ = dir.Close()
			return nil, errors.New("trace directory must be owned by the service user with mode 0700")
		}
	} else if (owner != 0 && owner != os.Geteuid()) || (mode.Perm()&0022 != 0 && mode&os.ModeSticky == 0) {
		_ = dir.Close()
		return nil, errors.New("untrusted trace temp ancestor")
	}
	return dir, nil
}

// Each caller supplies a single path component. Openat refuses symlinks
// even when their target stays within the parent directory.
func openLocalAt(parent *os.File, name string, flags int, mode uint32) (*os.File, error) {
	fd, err := unix.Openat(int(parent.Fd()), name, flags|unix.O_CLOEXEC|unix.O_NOFOLLOW, mode)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), filepath.Join(parent.Name(), name)), nil
}

func appendLocalEvent(path string, write localWrite) error {
	row, err := json.Marshal(write.event)
	if err != nil {
		return errors.New("encode JSONL event")
	}
	root, err := openLocalInstance(path, write.start)
	if err != nil {
		return err
	}
	defer root.Close()
	dir, err := openLocalDirectory(root, write.trace.date, true, write.start)
	if err != nil {
		return fmt.Errorf("open trace date directory: %w", err)
	}
	defer dir.Close()
	flags := os.O_WRONLY | os.O_APPEND | unix.O_NONBLOCK
	if write.start {
		flags |= os.O_CREATE | os.O_EXCL
	}
	file, err := openLocalAt(dir, write.trace.file, flags, 0600)
	if err != nil {
		return fmt.Errorf("open JSONL file: %w", err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return fmt.Errorf("stat JSONL file: %w", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() || stat.Nlink != 1 || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		_ = file.Close()
		return errors.New("JSONL file must be private, regular and owned by the service user")
	}
	_, writeErr := file.Write(append(row, '\n'))
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return fmt.Errorf("append JSONL event: %w", err)
	}
	return nil
}

// localBody keeps JSON objects and arrays structured and preserves other bodies
// as text. Encoding runs in the local writer after the capture limit checks.
type localBody string

func (body localBody) MarshalJSON() ([]byte, error) {
	if trimmed := strings.Trim(string(body), " \t\r\n"); trimmed != "" && (trimmed[0] == '{' || trimmed[0] == '[') {
		if raw := []byte(trimmed); json.Valid(raw) {
			return raw, nil
		}
	}
	return json.Marshal(string(body))
}
