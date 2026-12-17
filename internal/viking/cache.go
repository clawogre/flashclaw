package viking

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sync/singleflight"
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
	notes     []Summary
	refreshed time.Time
}

type Cache struct {
	store   *Store
	log     *zap.Logger
	flights singleflight.Group
	mu      sync.Mutex
	entries map[summaryKey]snapshotPart
	now     func() time.Time
}

func NewCache(s *Store, log *zap.Logger) *Cache {
	return &Cache{store: s, log: log, entries: map[summaryKey]snapshotPart{}, now: time.Now}
}

func (c *Cache) get(k summaryKey) snapshotPart {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.entries[k]
}

func (c *Cache) load(ctx context.Context, k summaryKey) []Summary {
	fresh := func(v snapshotPart) bool { return !v.refreshed.IsZero() && c.now().Sub(v.refreshed) < 5*time.Minute }
	if old := c.get(k); fresh(old) {
		return old.notes
	}
	ch := c.flights.DoChan(k.detail+":"+k.uri, func() (any, error) {
		old := c.get(k)
		if fresh(old) {
			return old.notes, nil
		}
		req, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		notes, err := c.refresh(req, k, old.notes)
		if Missing(err) {
			// A missing summary or a failed later listing page does not prove deletion.
			if _, statErr := c.store.directory(req, k.uri); Missing(statErr) {
				notes, err = nil, nil
			}
		}
		if err != nil {
			c.log.Warn("Refresh Viking memory failed", zap.String("uri", k.uri), zap.String("detail", k.detail), zap.Error(err))
			return old.notes, nil
		}
		c.mu.Lock()
		c.entries[k] = snapshotPart{notes, c.now()}
		c.mu.Unlock()
		return notes, nil
	})
	select {
	case r := <-ch:
		return r.Val.([]Summary)
	case <-ctx.Done():
		return c.get(k).notes
	}
}

func (c *Cache) refresh(ctx context.Context, k summaryKey, old []Summary) ([]Summary, error) {
	if k.detail != dayChildren {
		var text string
		var err error
		if k.detail == abstract {
			text, err = c.store.client.Abstract(ctx, k.uri)
		} else {
			text, err = c.store.client.Overview(ctx, k.uri)
		}
		if err != nil {
			return nil, err
		}
		text = stripGuide(text)
		if text == "" {
			return nil, nil
		}
		return []Summary{{k.uri, k.detail, text}}, nil
	}
	children, err := c.store.children(ctx, k.uri)
	if err != nil {
		return nil, err
	}
	// A successful listing is authoritative for membership, even if a child read fails.
	previous := make(map[summaryKey]Summary, len(old))
	for _, note := range old {
		previous[summaryKey{note.URI, note.Detail}] = note
	}
	notes := make([]Summary, len(children))
	workers := min(4, len(children))
	var wg sync.WaitGroup
	for worker := range workers {
		wg.Go(func() {
			for i := worker; i < len(children); i += workers {
				child := children[i]
				detail := ""
				if child.dir {
					detail = overview
				}
				if ctx.Err() != nil {
					notes[i] = previous[summaryKey{child.uri, detail}]
					continue
				}
				var text string
				var err error
				if child.dir {
					text, err = c.store.client.Overview(ctx, child.uri)
					text = stripGuide(text)
				} else {
					text, err = c.store.client.Read(ctx, child.uri, 0, -1)
				}
				if err != nil {
					c.log.Warn("Read Viking memory child failed", zap.String("uri", child.uri), zap.Error(err))
					notes[i] = previous[summaryKey{child.uri, detail}]
				} else {
					notes[i] = Summary{child.uri, detail, text}
				}
			}
		})
	}
	wg.Wait()
	return slices.DeleteFunc(notes, func(n Summary) bool { return n.URI == "" }), nil
}

// Snapshot refreshes five parts under one waiting budget and preserves display order.
func (c *Cache) Snapshot(ctx context.Context, now time.Time) []Summary {
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	keys := []summaryKey{
		{Month(monthStart.AddDate(0, -1, 0)), abstract},
		{Month(now), overview},
		{Day(now.AddDate(0, 0, -2)), abstract},
		{Day(now.AddDate(0, 0, -1)), overview},
		{Day(now), dayChildren},
	}
	c.mu.Lock()
	for k := range c.entries {
		if !slices.Contains(keys, k) {
			delete(c.entries, k)
		}
	}
	c.mu.Unlock()
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	results := make([][]Summary, len(keys))
	var wg sync.WaitGroup
	for i, k := range keys {
		wg.Go(func() { results[i] = c.load(wait, k) })
	}
	wg.Wait()
	return slices.Concat(results...)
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
