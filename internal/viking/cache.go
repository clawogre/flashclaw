package viking

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	ov "github.com/volcengine/OpenViking/sdk/go"
	"go.uber.org/zap"
)

type Summary struct {
	URI, Detail, Text string
}

const (
	abstract    = "abstract"
	overview    = "overview"
	dayChildren = "children"
	cacheTTL    = 5 * time.Minute
	retryDelay  = 30 * time.Second
)

type summaryKey struct{ uri, detail string }

type snapshotPart struct {
	notes    []Summary
	next     time.Time
	listNext time.Time
	children []cachedChild
	overview overviewState
}

type cachedChild struct {
	source   entry
	note     Summary
	overview overviewState
	next     time.Time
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
func (c *Cache) Snapshot(ctx context.Context, turnTime time.Time) []Summary {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil || c.ctx.Err() != nil {
		return nil
	}
	// The caller supplies the workspace zone, not the scheduling instant. A late
	// pre-midnight turn must not supersede a refresh already running for today.
	clock := c.now()
	now := clock.In(turnTime.Location())
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	today := Day(now)
	keys := []summaryKey{
		{Month(monthStart.AddDate(0, -1, 0)), abstract}, {Month(now), overview},
		{Day(now.AddDate(0, 0, -2)), abstract}, {Day(now.AddDate(0, 0, -1)), overview}, {today, dayChildren},
	}
	if c.day != today {
		if c.running != nil {
			c.running()
			c.running = nil
		}
		c.day = today
	}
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
			parts[i] = c.refresh(ctx, k, old[k])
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
func cacheRead[T any](ctx context.Context, c *Cache, uri, stage string, read func(context.Context) (T, error), extra ...zap.Field) (T, error) {
	req, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	start := time.Now()
	v, err := read(req)
	if err == nil {
		err = req.Err()
	}
	if ctx.Err() == nil && err != nil {
		fields := []zap.Field{zap.String("uri", uri), zap.String("stage", stage), zap.Duration("elapsed", time.Since(start))}
		fields = append(fields, extra...)
		api, isAPI := errors.AsType[*ov.Error](err)
		if isAPI {
			fields = append(fields, zap.Int("http_status", api.StatusCode))
		}
		source := ""
		switch {
		case errors.Is(req.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded):
			source = "client"
		case isAPI && (api.StatusCode == http.StatusRequestTimeout || api.StatusCode == http.StatusGatewayTimeout || api.Code == "TIMEOUT" || api.Code == "DEADLINE_EXCEEDED"):
			source = "upstream"
		}
		if source != "" {
			c.log.Warn("Viking memory refresh timed out", append(fields, zap.String("timeout_source", source), zap.Duration("timeout", c.timeout))...)
		} else if !Missing(err) {
			c.log.Warn("Viking memory refresh failed", fields...)
		}
	}
	return v, err
}

func (c *Cache) refresh(ctx context.Context, k summaryKey, old snapshotPart) snapshotPart {
	if k.detail == dayChildren {
		return c.refreshDay(ctx, k.uri, old)
	}
	if k.detail == overview {
		state, err := c.refreshOverview(ctx, k.uri, old.overview)
		if err != nil {
			return c.failedPart(ctx, k.uri, old, err)
		}
		return snapshotPart{overview: state, next: state.next(), notes: []Summary{{k.uri, overview, state.render(k.uri)}}}
	}
	text, err := cacheRead(ctx, c, k.uri, abstract, func(req context.Context) (string, error) { return c.store.client.Abstract(req, k.uri) })
	text = stripGuide(text)
	if err != nil {
		return c.failedPart(ctx, k.uri, old, err)
	}
	part := snapshotPart{next: c.now().Add(cacheTTL)}
	if text != "" {
		part.notes = []Summary{{k.uri, k.detail, text}}
	}
	return part
}

func (c *Cache) failedPart(ctx context.Context, uri string, old snapshotPart, err error) snapshotPart {
	if Missing(err) { // Missing detail or one failed page does not prove deletion.
		_, statErr := cacheRead(ctx, c, uri, "stat", func(req context.Context) (bool, error) { return c.store.directory(req, uri) })
		if Missing(statErr) {
			return snapshotPart{next: c.now().Add(cacheTTL)}
		}
	}
	old.next = c.now().Add(retryDelay)
	return old
}

func (c *Cache) refreshDay(ctx context.Context, uri string, old snapshotPart) snapshotPart {
	listNext := old.listNext
	var children []cachedChild
	if c.now().Before(listNext) {
		// Published snapshots are immutable, including while readers use them.
		children = slices.Clone(old.children)
	} else {
		rows, err := c.listChildren(ctx, uri)
		if err != nil {
			return c.failedPart(ctx, uri, old, err)
		}
		listNext = c.now().Add(cacheTTL)
		previous := make(map[entry]cachedChild, len(old.children))
		for _, v := range old.children {
			previous[v.source] = v
		}
		children = make([]cachedChild, len(rows))
		for i, row := range rows {
			children[i] = previous[row]
			children[i].source = row
		}
	}
	c.readChildren(ctx, children)
	part := snapshotPart{next: listNext, listNext: listNext, children: children}
	for _, v := range children {
		if v.note.URI != "" {
			part.notes = append(part.notes, v.note)
		}
		if v.next.Before(part.next) {
			part.next = v.next
		}
	}
	return part
}

func (c *Cache) readChildren(ctx context.Context, children []cachedChild) {
	now := c.now()
	workers := min(4, len(children))
	var group sync.WaitGroup
	for worker := range workers {
		group.Go(func() {
			for i := worker; i < len(children) && ctx.Err() == nil; i += workers {
				child := &children[i]
				if now.Before(child.next) {
					continue
				}
				src := child.source
				if src.dir {
					state, err := c.refreshOverview(ctx, src.uri, child.overview)
					if err != nil {
						child.next = c.now().Add(retryDelay)
						continue
					}
					child.overview = state
					child.note = Summary{src.uri, overview, state.render(src.uri)}
					child.next = state.next()
					continue
				}
				text, err := cacheRead(ctx, c, src.uri, "read", func(req context.Context) (string, error) {
					return c.store.client.Read(req, src.uri, 0, -1)
				})
				if err != nil {
					child.next = c.now().Add(retryDelay)
					continue
				}
				child.note = Summary{src.uri, "", text}
				child.next = c.now().Add(cacheTTL)
			}
		})
	}
	group.Wait()
}

func (c *Cache) listChildren(ctx context.Context, uri string) ([]entry, error) {
	return listChildren(uri, func(offset int) (*ov.ListPage, error) {
		return cacheRead(ctx, c, uri, "list", func(req context.Context) (*ov.ListPage, error) {
			return c.store.childPage(req, uri, offset)
		}, zap.Int("offset", offset))
	})
}

func (c *Cache) refreshOverview(ctx context.Context, uri string, old overviewState) (overviewState, error) {
	return refreshOverview(ctx, uri, old, c.now, c.listChildren, func(ctx context.Context, child, detail string) (string, error) {
		return cacheRead(ctx, c, child, detail, func(req context.Context) (string, error) {
			return c.store.overviewText(req, child, detail)
		})
	})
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
