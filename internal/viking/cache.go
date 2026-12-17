package viking

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

type Summary struct {
	URI, Detail, Text string
}

const (
	abstract    = "abstract"
	overview    = "overview"
	dayChildren = "children"
)

type summaryKey struct{ uri, detail string }

type snapshotPart struct {
	notes []Summary
	next  time.Time
}

type Cache struct {
	store   *Store
	log     *zap.Logger
	ctx     context.Context
	cancel  context.CancelFunc
	mu      sync.Mutex
	wg      sync.WaitGroup
	day     string
	running context.CancelFunc
	entries map[summaryKey]snapshotPart
	now     func() time.Time
	timeout time.Duration
}

func NewCache(parent context.Context, s *Store, log *zap.Logger) *Cache {
	ctx, cancel := context.WithCancel(parent)
	return &Cache{store: s, log: log, ctx: ctx, cancel: cancel, now: time.Now, timeout: 45 * time.Second}
}

func (c *Cache) Close() {
	c.mu.Lock()
	c.cancel()
	c.mu.Unlock()
	c.wg.Wait()
}

// Snapshot only schedules work. It never waits for OpenViking, including on cold start.
func (c *Cache) Snapshot(ctx context.Context, now time.Time) []Summary {
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	today := Day(now)
	keys := []summaryKey{
		{Month(monthStart.AddDate(0, -1, 0)), abstract}, {Month(now), overview},
		{Day(now.AddDate(0, 0, -2)), abstract}, {Day(now.AddDate(0, 0, -1)), overview}, {today, dayChildren},
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil || c.ctx.Err() != nil {
		return nil
	}
	if c.day != today {
		if c.running != nil {
			c.running()
			c.running = nil
		}
		c.day = today
	}
	clock := c.now()
	var out []Summary
	var work []summaryKey
	for _, k := range keys {
		part := c.entries[k]
		out = append(out, part.notes...)
		if !clock.Before(part.next) {
			work = append(work, k)
		}
	}
	if c.running == nil && len(work) > 0 {
		run, cancel := context.WithCancel(c.ctx)
		c.running = cancel
		old := c.entries
		c.wg.Go(func() { defer cancel(); c.refreshRound(run, keys, work, old) })
	}
	return out
}

func (c *Cache) refreshRound(ctx context.Context, keys, work []summaryKey, old map[summaryKey]snapshotPart) {
	// Publish once, never expose the order in which the five remote parts finished.
	parts := make([]snapshotPart, len(work))
	var group sync.WaitGroup
	for i, k := range work {
		group.Go(func() {
			notes, ok := c.refresh(ctx, k, old[k].notes)
			ttl := 5 * time.Minute
			if !ok {
				ttl = 30 * time.Second
			}
			parts[i] = snapshotPart{notes: notes, next: c.now().Add(ttl)}
		})
	}
	group.Wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	// A closed cache or a superseded date cannot publish.
	if ctx.Err() != nil {
		return
	}
	next := make(map[summaryKey]snapshotPart, len(keys))
	for _, k := range keys {
		next[k] = old[k]
	}
	for i, k := range work {
		next[k] = parts[i]
	}
	c.entries = next
	c.running = nil
}

// Give each operation its own deadline. A slow file cannot use the deadline of
// every file that follows it. Never log response bodies or remote error text.
func cacheRead[T any](ctx context.Context, c *Cache, uri, stage string, read func(context.Context) (T, error)) (T, error) {
	req, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	start := time.Now()
	v, err := read(req)
	if err == nil {
		err = req.Err()
	}
	if ctx.Err() == nil && err != nil {
		fields := []zap.Field{zap.String("uri", uri), zap.String("stage", stage), zap.Duration("elapsed", time.Since(start))}
		if errors.Is(req.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
			c.log.Warn("Viking memory refresh timed out", append(fields, zap.Duration("timeout", c.timeout))...)
		} else if !Missing(err) {
			c.log.Warn("Viking memory refresh failed", fields...)
		}
	}
	return v, err
}

func (c *Cache) refresh(ctx context.Context, k summaryKey, old []Summary) ([]Summary, bool) {
	var notes []Summary
	var err error
	if k.detail == dayChildren {
		var children []entry
		children, err = cacheRead(ctx, c, k.uri, "list", func(req context.Context) ([]entry, error) { return c.store.children(req, k.uri) })
		if err == nil {
			return c.readChildren(ctx, children, old)
		}
	} else {
		read := c.store.client.Overview
		if k.detail == abstract {
			read = c.store.client.Abstract
		}
		var text string
		text, err = cacheRead(ctx, c, k.uri, k.detail, func(req context.Context) (string, error) { return read(req, k.uri) })
		if err == nil {
			if text = stripGuide(text); text != "" {
				notes = []Summary{{k.uri, k.detail, text}}
			}
			return notes, true
		}
	}
	if Missing(err) { // A missing summary or later listing page is not proof of deletion.
		_, statErr := cacheRead(ctx, c, k.uri, "stat", func(req context.Context) (bool, error) { return c.store.directory(req, k.uri) })
		if Missing(statErr) {
			return nil, true
		}
	}
	return old, false
}

func (c *Cache) readChildren(ctx context.Context, children []entry, old []Summary) ([]Summary, bool) {
	previous := make(map[summaryKey]Summary, len(old))
	for _, n := range old {
		previous[summaryKey{n.URI, n.Detail}] = n
	}
	notes := make([]Summary, len(children))
	workers := min(4, len(children))
	var group sync.WaitGroup
	var failed atomic.Bool
	for worker := range workers {
		group.Go(func() {
			for i := worker; i < len(children) && ctx.Err() == nil; i += workers {
				child := children[i]
				detail := ""
				stage := "read"
				if child.dir {
					stage = overview
					detail = overview
				}
				text, err := cacheRead(ctx, c, child.uri, stage, func(req context.Context) (string, error) {
					if child.dir {
						return c.store.client.Overview(req, child.uri)
					}
					return c.store.client.Read(req, child.uri, 0, -1)
				})
				if err != nil {
					failed.Store(true)
					notes[i] = previous[summaryKey{child.uri, detail}]
					continue
				}
				if child.dir {
					text = stripGuide(text)
				}
				notes[i] = Summary{child.uri, detail, text}
			}
		})
	}
	group.Wait()
	return slices.DeleteFunc(notes, func(n Summary) bool { return n.URI == "" }), !failed.Load() && ctx.Err() == nil
}

func stripGuide(s string) string {
	var out []string
	skip := false
	for line := range strings.SplitSeq(s, "\n") {
		if strings.HasPrefix(line, "## ") || strings.HasPrefix(line, "# ") {
			skip = false
		}
		switch strings.TrimSpace(line) {
		case "## 使用指引", "## Usage Guide":
			skip = true
		}
		if !skip {
			out = append(out, line)
		}
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}
