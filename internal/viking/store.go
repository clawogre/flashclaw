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

func Day(t time.Time) string { return Month(t) + "/" + t.Format("060102") }

type Store struct{ client *ov.Client }

func New(url, key string) (*Store, error) {
	c, e := ov.NewClient(ov.Config{BaseURL: url, APIKey: key, HTTPClient: sdkHTTPClient()})
	if e != nil {
		return nil, e
	}
	return &Store{c}, nil
}

func (s *Store) Close() { s.client.CloseIdleConnections() }

func Missing(err error) bool { return ov.IsCode(err, "NOT_FOUND") }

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

// PrepareRead returns the resource type and the read it selects, without
// fetching the content. The progress label reuses the same stat as the read.
func (s *Store) PrepareRead(ctx context.Context, uri string) (isDir bool, read func() (string, error), err error) {
	if !strings.HasPrefix(uri, "viking://") {
		return false, nil, errors.New("expected a Viking URI")
	}
	dir, err := s.directory(ctx, uri)
	if err != nil {
		return false, nil, err
	}
	if dir {
		return true, func() (string, error) { return s.readOverview(ctx, uri) }, nil
	}
	return false, func() (string, error) { return s.client.Read(ctx, uri, 0, -1) }, nil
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
	return listChildren(uri, func(offset int) (*ov.ListPage, error) { return s.childPage(ctx, uri, offset) })
}

func (s *Store) childPage(ctx context.Context, uri string, offset int) (*ov.ListPage, error) {
	off := false
	return s.client.ListPage(ctx, uri, &ov.ListOptions{Offset: offset, Limit: 128, IncludeAbstract: &off, IncludeOverview: &off})
}

// Only a complete listing can replace the cached membership.
func listChildren(uri string, pageAt func(int) (*ov.ListPage, error)) ([]entry, error) {
	var entries []entry
	prefix := strings.TrimRight(uri, "/") + "/"
	if prefix == "viking:/" {
		prefix = "viking://"
	}
	seen := map[string]bool{}
	for offset := 0; ; {
		page, e := pageAt(offset)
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
			entries = append(entries, entry{prefix + name, dir})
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

func (s *Store) collect(ctx context.Context, children []entry, parts *[]string) error {
	for _, child := range children {
		if child.dir {
			sub, e := s.children(ctx, child.uri)
			if e != nil {
				return e
			}
			if len(sub) == 0 {
				return fmt.Errorf("%w: %s", errEmptyBody, child.uri)
			}
			if e := s.collect(ctx, sub, parts); e != nil {
				return e
			}
		} else {
			text, e := s.client.Read(ctx, child.uri, 0, -1)
			if e != nil {
				return e
			}
			if strings.TrimSpace(text) == "" {
				return fmt.Errorf("%w: %s", errEmptyBody, child.uri)
			}
			*parts = append(*parts, text)
		}
	}
	return nil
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
	var parts []string
	if err := s.collect(ctx, children, &parts); err != nil {
		return "", err
	}
	return strings.Join(parts, "\n\n"), nil
}

const entryNamesPerMinute = 60

var sequence atomic.Uint64

func entryName(day time.Time, n uint64) string {
	return fmt.Sprintf("%s%02d.md", day.Format("060102-1504"), n%entryNamesPerMinute)
}

func (s *Store) Add(ctx context.Context, day time.Time, text string) (string, error) {
	dir, e := os.MkdirTemp("", "flashclaw-entry-*")
	if e != nil {
		return "", e
	}
	defer os.RemoveAll(dir)
	parent := Day(day)
	for range entryNamesPerMinute {
		name := entryName(day, sequence.Add(1)-1)
		uri := parent + "/" + name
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
		if err := s.submitImport(ctx, path, parent, uri, text); err != nil {
			return "", err
		}
		return uri, nil
	}
	return "", errors.New("all memory entry names occupied for this minute")
}
