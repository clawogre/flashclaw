// Package viking adapts the official OpenViking HTTP SDK to workspace memory.
package viking

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	ov "github.com/volcengine/OpenViking/sdk/go"
)

const Root = "viking://user/default/resources/fc"

func Month(t time.Time) string { return Root + "/" + t.Format("0601") }
func Day(t time.Time) string   { return Month(t) + "/" + t.Format("060102") }

type Store struct{ client *ov.Client }

func New(url, key string) (*Store, error) {
	c, e := ov.NewClient(ov.Config{BaseURL: url, APIKey: key, HTTPClient: sdkHTTPClient()})
	if e != nil {
		return nil, e
	}
	return &Store{c}, nil
}
func (s *Store) Close()      { s.client.CloseIdleConnections() }
func Missing(err error) bool { return ov.IsCode(err, "NOT_FOUND") }
func (s *Store) Summary(ctx context.Context, uri string, level int) (string, error) {
	if level == 0 {
		return s.client.Abstract(ctx, uri)
	}
	return s.client.Overview(ctx, uri)
}
func (s *Store) directory(ctx context.Context, uri string) (bool, error) {
	m, e := s.client.Stat(ctx, uri)
	if e != nil {
		return false, e
	}
	dir, ok := m["isDir"].(bool)
	if !ok {
		return false, errors.New("OpenViking stat missing isDir")
	}
	return dir, nil
}
func (s *Store) Read(ctx context.Context, uri string) (string, error) {
	if !strings.HasPrefix(uri, "viking://") {
		return "", errors.New("expected a Viking URI")
	}
	dir, e := s.directory(ctx, uri)
	if e != nil {
		return "", e
	}
	if dir {
		return s.client.Overview(ctx, uri)
	}
	return s.client.Read(ctx, uri, 0, -1)
}

// Search mirrors `ov search --mode context QUERY`: use the CLI's global target
// and default limit, and prefer the digest over the rendered context. Transport
// errors are not an empty search result. Query text is never interpreted as flags.
func (s *Store) Search(ctx context.Context, query string) (string, error) {
	result, err := s.client.SearchContext(ctx, query, &ov.SearchContextOptions{Limit: new(10), Extra: map[string]any{"target_uri": ""}})
	if err != nil {
		return "", err
	}
	if result.Digest != "" {
		return result.Digest, nil
	}
	if result.Rendered != "" {
		return result.Rendered, nil
	}
	return "No context found.", nil
}

type entry struct {
	uri string
	dir bool
}

func (s *Store) children(ctx context.Context, uri string) ([]entry, error) {
	var entries []entry
	seen := map[string]bool{}
	off := false
	for offset := 0; ; {
		page, e := s.client.ListPage(ctx, uri, &ov.ListOptions{Offset: offset, Limit: 128, IncludeAbstract: &off, IncludeOverview: &off})
		if e != nil {
			return nil, e
		}
		for _, v := range page.Result {
			m, ok := v.(map[string]any)
			if !ok {
				return nil, errors.New("invalid Viking directory entry")
			}
			name, _ := m["name"].(string)
			dir, ok := m["isDir"].(bool)
			if !ok || name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
				return nil, errors.New("invalid Viking child name or type")
			}
			if seen[name] {
				return nil, errors.New("duplicate Viking pagination entry")
			}
			seen[name] = true
			entries = append(entries, entry{uri + "/" + name, dir})
		}
		if !page.HasMore {
			break
		}
		if len(page.Result) == 0 {
			return nil, errors.New("directory pagination did not advance")
		}
		offset += len(page.Result)
	}
	// Numeric split suffixes must not sort _10.md before _2.md.
	sort.Slice(entries, func(i, j int) bool { return naturalLess(entries[i].uri, entries[j].uri) })
	return entries, nil
}
func naturalLess(a, b string) bool {
	split := func(s string) (string, int) {
		p, n, ok := strings.Cut(strings.TrimSuffix(filepath.Base(s), ".md"), "_")
		if ok {
			if i, e := strconv.Atoi(n); e == nil {
				return p, i
			}
		}
		return filepath.Base(s), -1
	}
	pa, ia := split(a)
	pb, ib := split(b)
	if pa == pb && ia != ib {
		return ia < ib
	}
	return a < b
}
func (s *Store) collect(ctx context.Context, children []entry) ([]string, error) {
	var parts []string
	for _, child := range children {
		if child.dir {
			sub, e := s.children(ctx, child.uri)
			if e != nil {
				return nil, e
			}
			if len(sub) == 0 {
				return nil, fmt.Errorf("empty memory resource: %s", child.uri)
			}
			text, e := s.collect(ctx, sub)
			if e != nil {
				return nil, e
			}
			parts = append(parts, text...)
		} else {
			text, e := s.client.Read(ctx, child.uri, 0, -1)
			if e != nil {
				return nil, e
			}
			if strings.TrimSpace(text) == "" {
				return nil, fmt.Errorf("empty memory file: %s", child.uri)
			}
			parts = append(parts, text)
		}
	}
	return parts, nil
}
func (s *Store) Existing(ctx context.Context, day time.Time) (string, error) {
	uri := Day(day)
	// Only an absent day directory means no existing memories. A failed listing
	// (including NOT_FOUND on a later page) must abort extraction, not silently
	// turn a partially read directory into an empty day.
	dir, e := s.directory(ctx, uri)
	if Missing(e) {
		return "", nil
	}
	if e != nil {
		return "", e
	}
	if !dir {
		return "", fmt.Errorf("memory day is not a directory: %s", uri)
	}
	children, e := s.children(ctx, uri)
	if e != nil {
		return "", e
	}
	parts, e := s.collect(ctx, children)
	return strings.Join(parts, "\n\n"), e
}

var sequence atomic.Uint64

func nextName(day time.Time) string {
	n := (sequence.Add(1) - 1) % 1296
	digits := "0123456789abcdefghijklmnopqrstuvwxyz"
	return fmt.Sprintf("%s-%c%c.md", day.Format("060102-150405"), digits[n/36], digits[n%36])
}
func (s *Store) Add(ctx context.Context, day time.Time, text string) (string, error) {
	dir, e := os.MkdirTemp("", "flashclaw-entry-*")
	if e != nil {
		return "", e
	}
	defer os.RemoveAll(dir)
	for range 1296 {
		name := nextName(day)
		uri := Day(day) + "/" + name
		_, e = s.client.Stat(ctx, uri)
		if e == nil {
			continue
		}
		if !Missing(e) {
			return "", e
		}
		path := filepath.Join(dir, name)
		if e = os.WriteFile(path, []byte(text), 0600); e != nil {
			return "", e
		}
		result, e := s.client.AddResource(ctx, path, &ov.AddResourceOptions{To: uri})
		if e != nil {
			return "", e
		}
		root, _ := result["root_uri"].(string)
		if strings.TrimRight(root, "/") != uri {
			return "", fmt.Errorf("unexpected OpenViking import destination for %s", uri)
		}
		isDir, e := s.directory(ctx, uri)
		if e != nil {
			return "", e
		}
		if isDir {
			children, e := s.children(ctx, uri)
			if e != nil {
				return "", e
			}
			parts, e := s.collect(ctx, children)
			if e != nil {
				return "", e
			}
			if len(parts) == 0 {
				return "", errors.New("resource accepted without readable contents")
			}
		} else {
			body, e := s.client.Read(ctx, uri, 0, -1)
			if e != nil {
				return "", e
			}
			if strings.TrimSpace(body) == "" {
				return "", errors.New("resource has no readable contents")
			}
		}
		return uri, nil
	}
	return "", errors.New("all memory entry names occupied for this second")
}
