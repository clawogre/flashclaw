package memory

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode"

	"flashclaw/internal/vision"
)

// EntryStore handles only the complete daily text and individual imports. Chat
// summaries intentionally use a different interface and may be stale.
type EntryStore interface {
	Existing(context.Context, time.Time) (string, error)
	Add(context.Context, time.Time, string) (string, error)
}

type memoryEntry struct {
	Type  string   `json:"type"`
	Title string   `json:"title"`
	Body  string   `json:"body"`
	Refs  []string `json:"refs"`
}

// Validate the whole batch before a caller can publish its first note.
func decodeEntries(response string) ([]string, error) {
	var entries []memoryEntry
	if json.Unmarshal([]byte(response), &entries, json.RejectUnknownMembers(true)) != nil || entries == nil {
		return nil, &invalidSummaryError{reason: "expected_json_array_of_memory_objects"}
	}
	notes := make([]string, 0, len(entries))
	for _, entry := range entries {
		note, ok := entry.markdown()
		if !ok {
			return nil, &invalidSummaryError{reason: "invalid_memory_entry"}
		}
		notes = append(notes, note)
	}
	return notes, nil
}

func (e memoryEntry) markdown() (string, bool) {
	switch e.Type {
	case "事实", "偏好", "决定", "状态", "经验", "教训":
	default:
		return "", false
	}
	title := strings.TrimSpace(e.Title)
	if title == "" || strings.ContainsAny(e.Title, "\r\n\v\f\u0085\u2028\u2029\x00") || strings.ContainsRune(e.Body, 0) || e.Refs == nil {
		return "", false
	}
	var note strings.Builder
	note.WriteString("# [" + e.Type + "] " + title)
	if strings.TrimSpace(e.Body) != "" {
		note.WriteString("\n\n")
		note.WriteString(strings.Trim(e.Body, "\r\n"))
	}
	for i, ref := range e.Refs {
		if !validEntryRef(ref) {
			return "", false
		}
		if i == 0 {
			note.WriteString("\n\n引用：")
		}
		note.WriteString("\n- " + ref)
	}
	return note.String(), true
}

// validEntryRef checks syntax only. Saving a reference never opens the target.
func validEntryRef(ref string) bool {
	if id, ok := strings.CutPrefix(ref, "image://"); ok {
		return vision.IsID(id)
	}
	if strings.ContainsFunc(ref, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return false
	}
	u, err := url.Parse(ref)
	if err != nil || u.User != nil {
		return false
	}
	switch u.Scheme {
	case "viking", "http", "https":
		return u.Hostname() != ""
	case "file":
		return strings.HasPrefix(ref, "file://") && (u.Host == "" || strings.EqualFold(u.Host, "localhost")) &&
			strings.HasPrefix(u.Path, "/") && u.Path != "/" && !strings.ContainsRune(u.Path, 0)
	default:
		return false
	}
}

// A failed batch deliberately leaves completed imports in place. The caller
// advances the epoch only on success. The next attempt extracts again against
// that day's actual stored bodies; it does not replay this batch.
func publishEntries(ctx context.Context, store EntryStore, day time.Time, entries []string, onStored func(string)) error {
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
