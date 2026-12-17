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
func (s *Entries) Snapshot(_ context.Context, d time.Time) []viking.Summary {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := viking.Day(d)
	var notes []viking.Summary
	for i, text := range s.days[key] {
		notes = append(notes, viking.Summary{URI: fmt.Sprintf("%s/%d.md", key, i+1), Text: text})
	}
	return notes
}
