package viking

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	ov "github.com/volcengine/OpenViking/sdk/go"
	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
)

var errEmptyBody = errors.New("empty memory body")

func (s *Store) importedParts(ctx context.Context, uri string) ([]string, error) {
	dir, err := s.directory(ctx, uri)
	if err != nil {
		return nil, err
	}
	if !dir {
		text, err := s.client.Read(ctx, uri, 0, -1)
		if err != nil {
			return nil, err
		}
		return []string{text}, nil
	}
	children, err := s.children(ctx, uri)
	if err != nil {
		return nil, err
	}
	var parts []string
	err = s.collect(ctx, children, &parts)
	return parts, err
}

// An early receipt may omit root_uri, but must identify the asynchronous task.
// Only ever read the exact URI we submitted, never a server-supplied alternative.
func checkImportRoot(uri string, value any) error {
	if value == nil || value == "" {
		return nil
	}
	root, ok := value.(string)
	if !ok || strings.TrimRight(root, "/") != uri {
		return fmt.Errorf("unexpected import destination %v for %s", value, uri)
	}
	return nil
}

func (s *Store) importPublished(ctx context.Context, id, uri string, obs *importObservation) (bool, error) {
	task, err := s.client.GetTask(ctx, id)
	if err != nil {
		return false, fmt.Errorf("query import %s: %w", id, err)
	}
	if task == nil {
		return false, fmt.Errorf("import task %s not found", id)
	}
	status, _ := task["status"].(string)
	stage, _ := task["stage"].(string)
	obs.task(ctx, status, stage)
	switch status {
	case "failed", "cancelled", "cancelling":
		return false, fmt.Errorf("import task %s %s: %v", id, status, task["error"])
	case "pending", "running", "completed":
	default:
		return false, fmt.Errorf("import task %s returned unknown status %q", id, status)
	}
	if err := checkImportRoot(uri, task["resource_id"]); err != nil {
		return false, err
	}
	result, _ := task["result"].(map[string]any)
	if err := checkImportRoot(uri, result["root_uri"]); err != nil {
		return false, err
	}
	// The source phase has finished before processing_queue, which may still
	// be generating directory summaries. A completed task still needs a read.
	return status == "completed" || task["stage"] == "processing_queue", nil
}

func (s *Store) submitImport(ctx context.Context, path, uri, source string) error {
	ctx = servicelog.WithFields(ctx, zap.String("uri", uri), zap.Int("source_bytes", len(source)))
	started := time.Now()
	servicelog.Debug(ctx, importEvent, zap.String("event", "submit"))
	receipt, err := s.client.AddResource(ctx, path, &ov.AddResourceOptions{To: uri, CreateParent: new(true)})
	if err != nil {
		servicelog.Debug(ctx, importEvent, zap.String("event", "finish"), zap.String("outcome", "failed"), zap.String("decision", "submit_error"), zap.Int64("elapsed_ms", time.Since(started).Milliseconds()))
		return err
	}
	return s.awaitImport(ctx, uri, source, receipt, started)
}

func (s *Store) awaitImport(ctx context.Context, uri, source string, receipt map[string]any, started time.Time) (result error) {
	id, _ := receipt["task_id"].(string)
	root, _ := receipt["root_uri"].(string)
	ctx = servicelog.WithFields(ctx, zap.String("task_id", id))
	obs := importObservation{started: started, decision: "invalid_receipt"}
	defer func() { obs.finish(ctx, result) }()
	servicelog.Debug(ctx, importEvent, zap.String("event", "receipt"), zap.String("root_uri", root))
	if err := checkImportRoot(uri, receipt["root_uri"]); err != nil {
		return err
	}
	if id == "" && root == "" {
		return errors.New("import receipt missing task and destination")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	want := strings.Join(strings.Fields(source), " ")
	delay := 250 * time.Millisecond
	for {
		// A root-only receipt names a destination, not a publication stage.
		// Without task evidence the body must match the entire source.
		obs.polls++
		published := false
		if id != "" {
			var err error
			published, err = s.importPublished(ctx, id, uri, &obs)
			if err != nil {
				obs.decision = "task_error"
				return err
			}
		}
		parts, err := s.importedParts(ctx, uri)
		body := strings.Join(parts, "\n\n")
		state := "partial"
		switch {
		case err != nil && Missing(err):
			state = "not_found"
		case errors.Is(err, errEmptyBody):
			state = "empty"
		case err != nil:
			state = "read_error"
		case strings.TrimSpace(body) == "":
			state = "empty"
		case strings.Join(strings.Fields(body), " ") == want:
			state = "source_match"
		case published:
			state = "published_readable"
		}
		obs.read(ctx, state, parts)
		switch state {
		case "source_match", "published_readable":
			obs.decision = state
			return nil
		case "read_error":
			obs.decision = state
			return fmt.Errorf("read imported body %s: %w", uri, err)
		}

		select {
		case <-ctx.Done():
			obs.decision = "wait_ended"
			return fmt.Errorf("waiting for import %s at %s: %w", id, uri, ctx.Err())
		case <-time.After(delay):
		}
		delay = min(2*delay, 2*time.Second)
	}
}
