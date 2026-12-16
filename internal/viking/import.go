package viking

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

var errEmptyBody = errors.New("empty memory body")

func (s *Store) importedBody(ctx context.Context, uri string) (string, error) {
	dir, err := s.directory(ctx, uri)
	if err != nil {
		return "", err
	}
	if !dir {
		return s.client.Read(ctx, uri, 0, -1)
	}
	children, err := s.children(ctx, uri)
	if err != nil {
		return "", err
	}
	parts, err := s.collect(ctx, children)
	return strings.Join(parts, "\n\n"), err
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

func (s *Store) importPublished(ctx context.Context, id, uri string) (bool, error) {
	task, err := s.client.GetTask(ctx, id)
	if err != nil {
		return false, fmt.Errorf("query import %s: %w", id, err)
	}
	if task == nil {
		return false, fmt.Errorf("import task %s not found", id)
	}
	status, _ := task["status"].(string)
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

func (s *Store) awaitImport(ctx context.Context, uri, source string, receipt map[string]any) error {
	if err := checkImportRoot(uri, receipt["root_uri"]); err != nil {
		return err
	}
	id, _ := receipt["task_id"].(string)
	root, _ := receipt["root_uri"].(string)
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
		published := false
		if id != "" {
			var err error
			published, err = s.importPublished(ctx, id, uri)
			if err != nil {
				return err
			}
		}
		body, err := s.importedBody(ctx, uri)
		if err == nil && strings.TrimSpace(body) != "" {
			// If the source job is still running, a nonempty first fragment isn't
			// proof. Accept early only when the entire submitted text is visible.
			if published || strings.Join(strings.Fields(body), " ") == want {
				return nil
			}
		} else if err != nil && !Missing(err) && !errors.Is(err, errEmptyBody) {
			return fmt.Errorf("read imported body %s: %w", uri, err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for import %s at %s: %w", id, uri, ctx.Err())
		case <-time.After(delay):
		}
		delay = min(2*delay, 2*time.Second)
	}
}
