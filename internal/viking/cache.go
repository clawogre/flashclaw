package viking

import (
	"context"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sync/singleflight"
)

type Summary struct {
	URI       string    `json:"uri"`
	Level     string    `json:"level"`
	Text      string    `json:"text"`
	Refreshed time.Time `json:"refreshed_at"`
}
type summaryKey struct {
	uri   string
	level int
}
type Cache struct {
	store   *Store
	log     *zap.Logger
	flights singleflight.Group
	mu      sync.Mutex
	entries map[summaryKey]Summary
	now     func() time.Time
}

func NewCache(s *Store, log *zap.Logger) *Cache {
	return &Cache{store: s, log: log, entries: map[summaryKey]Summary{}, now: time.Now}
}
func (c *Cache) get(k summaryKey) Summary { c.mu.Lock(); defer c.mu.Unlock(); return c.entries[k] }
func (c *Cache) load(ctx context.Context, k summaryKey) Summary {
	fresh := func(v Summary) bool { return !v.Refreshed.IsZero() && c.now().Sub(v.Refreshed) < 5*time.Minute }
	old := c.get(k)
	if fresh(old) {
		return old
	}
	level := []string{"L0", "L1"}[k.level]
	key := level + ":" + k.uri
	ch := c.flights.DoChan(key, func() (any, error) {
		old := c.get(k)
		if fresh(old) {
			return old, nil
		}
		req, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		text, err := c.store.Summary(req, k.uri, k.level)
		if Missing(err) { // A missing overview does not prove the directory was deleted.
			_, statErr := c.store.directory(req, k.uri)
			if Missing(statErr) {
				c.mu.Lock()
				delete(c.entries, k)
				c.mu.Unlock()
				return Summary{}, nil
			}
		}
		if err != nil {
			c.log.Warn("Refresh Viking memory failed", zap.String("uri", k.uri), zap.String("level", level), zap.Error(err))
			return old, nil
		}
		v := Summary{k.uri, level, stripGuide(text), c.now()}
		c.mu.Lock()
		c.entries[k] = v
		c.mu.Unlock()
		return v, nil
	})
	select {
	case r := <-ch:
		return r.Val.(Summary)
	case <-ctx.Done():
		return c.get(k)
	}
}

// Snapshot refreshes all four keys within a shared waiting budget and preserves display order.
func (c *Cache) Snapshot(ctx context.Context, now time.Time) []Summary {
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	keys := []summaryKey{{Month(monthStart.AddDate(0, -1, 0)), 0}, {Month(now), 1}, {Day(now.AddDate(0, 0, -1)), 0}, {Day(now), 1}}
	c.mu.Lock()
	for k := range c.entries {
		keep := false
		for _, live := range keys {
			if live == k {
				keep = true
				break
			}
		}
		if !keep {
			delete(c.entries, k)
		}
	}
	c.mu.Unlock()
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	results := make([]Summary, len(keys))
	var wg sync.WaitGroup
	for i, k := range keys {
		wg.Go(func() { results[i] = c.load(wait, k) })
	}
	wg.Wait()
	out := make([]Summary, 0, 4)
	for _, v := range results {
		if v.Text != "" {
			out = append(out, v)
		}
	}
	return out
}
func stripGuide(s string) string {
	var out []string
	skip := false
	for _, line := range strings.Split(s, "\n") {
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
