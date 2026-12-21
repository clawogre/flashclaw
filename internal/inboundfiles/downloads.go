// Package inboundfiles tracks downloads for one authorized conversation generation.
package inboundfiles

import (
	"context"
	"errors"
	"io"
	"sync"

	"flashclaw/internal/generatedid"
)

// Status is returned by explicit queries. No download completion wakes a turn.
type Status struct {
	ID    string `json:"id"`
	State string `json:"state"`
	Bytes int64  `json:"received_bytes"`
	Total int64  `json:"total_bytes,omitempty"`
	Path  string `json:"path,omitempty"`
	Error string `json:"error,omitempty"`
}

type Reference struct {
	ID   string `json:"attachment_id,omitempty"`
	Path string `json:"path,omitempty"`
}

type File struct {
	mu     sync.Mutex
	status Status
}

func (f *File) snapshot() Status { f.mu.Lock(); defer f.mu.Unlock(); return f.status }

// Reference snapshots just the fields allowed in the message at dequeue. In
// particular, a failed transfer still contributes an ID, not an error notice.
func (f *File) Reference() Reference {
	s := f.snapshot()
	if s.State == "ready" {
		return Reference{Path: s.Path}
	}
	return Reference{ID: s.ID}
}

type task struct {
	f     *File
	fetch func(context.Context) (string, error)
}
type Scope struct {
	ctx     context.Context
	cancel  context.CancelFunc
	mu      sync.Mutex
	files   map[string]*File
	pending []task
	running bool
	wg      sync.WaitGroup
}

func New(parent context.Context) *Scope {
	ctx, cancel := context.WithCancel(parent)
	return &Scope{ctx: ctx, cancel: cancel, files: make(map[string]*File)}
}

// Start never waits for a transfer slot. A serial downloader per generation
// bounds active work independently of the number of messages waiting for inference.
func (s *Scope) Start(fetch func(context.Context) (string, error)) *File {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := generatedid.New(generatedid.Attachment)
	f := &File{status: Status{ID: id, State: "queued"}}
	if s.ctx.Err() != nil {
		f.status.State = "failed"
		f.status.Error = "download canceled"
		return f
	}
	s.files[id] = f
	s.pending = append(s.pending, task{f, fetch})
	if !s.running {
		s.running = true
		s.wg.Go(s.run)
	}
	return f
}
func (s *Scope) run() {
	for {
		s.mu.Lock()
		if s.ctx.Err() != nil || len(s.pending) == 0 {
			s.running = false
			s.mu.Unlock()
			return
		}
		next := s.pending[0]
		s.pending[0] = task{}
		s.pending = s.pending[1:]
		s.mu.Unlock()
		f := next.f
		f.mu.Lock()
		f.status.State = "downloading"
		f.mu.Unlock()
		path, err := next.fetch(context.WithValue(s.ctx, progressKey{}, f))
		f.mu.Lock()
		switch {
		case s.ctx.Err() != nil || errors.Is(err, context.Canceled):
			f.status.State, f.status.Error = "failed", "download canceled"
		case errors.Is(err, context.DeadlineExceeded):
			f.status.State, f.status.Error = "failed", "download timed out"
		case err != nil || path == "":
			f.status.State, f.status.Error = "failed", "could not fetch or register the attachment"
		default:
			f.status.State, f.status.Path = "ready", path
		}
		f.mu.Unlock()
	}
}
func (s *Scope) Query(id string) (Status, error) {
	s.mu.Lock()
	f := s.files[id]
	s.mu.Unlock()
	if s.ctx.Err() != nil || f == nil {
		return Status{}, errors.New("attachment unavailable in this conversation")
	}
	return f.snapshot(), nil
}

// Stop invalidates every handle immediately. Wait outside admission locks
// before releasing the channel resources used by a transfer.
func (s *Scope) Stop() {
	s.mu.Lock()
	s.cancel()
	s.files = nil
	clear(s.pending)
	s.pending = nil
	s.mu.Unlock()
}
func (s *Scope) Wait() { s.wg.Wait() }

type progressKey struct{}
type counted struct {
	io.Reader
	f *File
}

func (c counted) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	c.f.mu.Lock()
	c.f.status.Bytes += int64(n)
	c.f.mu.Unlock()
	return n, err
}
func Count(ctx context.Context, r io.Reader, total int64) io.Reader {
	f, _ := ctx.Value(progressKey{}).(*File)
	if f == nil {
		return r
	}
	f.mu.Lock()
	f.status.Total = max(0, total)
	f.mu.Unlock()
	return counted{r, f}
}
