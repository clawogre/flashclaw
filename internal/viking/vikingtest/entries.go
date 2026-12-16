// Package vikingtest provides an in-memory fixture for worker and channel tests.
package vikingtest

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"flashclaw/internal/viking"
)

type Entries struct {
	mu   sync.Mutex
	days map[string][]string
}

func (s *Entries) Existing(_ context.Context, d time.Time) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.days[viking.Day(d)], "\n\n"), nil
}
func (s *Entries) Add(_ context.Context, d time.Time, text string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.days == nil {
		s.days = map[string][]string{}
	}
	key := viking.Day(d)
	s.days[key] = append(s.days[key], text)
	return fmt.Sprintf("%s/%d.md", key, len(s.days[key])), nil
}
func (s *Entries) Snapshot(ctx context.Context, d time.Time) []viking.Summary {
	text, _ := s.Existing(ctx, d)
	if text == "" {
		return nil
	}
	return []viking.Summary{{URI: viking.Day(d), Level: "L1", Text: text, Refreshed: d.Truncate(time.Hour)}}
}
