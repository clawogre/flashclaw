package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// EntryStore handles only the complete daily text and individual imports. Chat
// summaries intentionally use a different interface and may be stale.
type EntryStore interface {
	Existing(context.Context, time.Time) (string, error)
	Add(context.Context, time.Time, string) (string, error)
}

// Parse the entire model response before publishing the first item. A Markdown
// entry may itself contain headings, lists, code fences and blank lines.
func decodeEntries(response string) ([]string, error) {
	var entries []string
	if !utf8.ValidString(response) || json.Unmarshal([]byte(response), &entries) != nil || entries == nil {
		return nil, &invalidSummaryError{reason: "expected_json_array_of_markdown_entries"}
	}
	for _, entry := range entries {
		if strings.TrimSpace(entry) == "" || strings.ContainsRune(entry, 0) {
			return nil, &invalidSummaryError{reason: "invalid_memory_entry"}
		}
	}
	return entries, nil
}

// A failed batch deliberately leaves completed imports in place. The caller
// advances the epoch only on success. The next attempt extracts again against
// that day's actual stored bodies; it does not replay this batch.
func publishEntries(ctx context.Context, store EntryStore, day time.Time, response string, onStored func(string)) error {
	entries, e := decodeEntries(response)
	if e != nil {
		return e
	}
	if store == nil {
		return errors.New("memory entry store unavailable")
	}
	for i, entry := range entries {
		if e := ctx.Err(); e != nil {
			return e
		}
		uri, e := store.Add(ctx, day, entry)
		if e != nil {
			return fmt.Errorf("publish entry %d/%d: %w", i+1, len(entries), e)
		}
		onStored(uri)
	}
	return nil
}
