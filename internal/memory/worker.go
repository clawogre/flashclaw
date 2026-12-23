// Package memory extracts shared conversation history into OpenViking entries.
package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model/codex"
)

const (
	pageSize       = 16
	maxHourlyItems = 512
)

type Summarizer func(context.Context, string, string) (string, error)

type Worker struct {
	longTerm            *os.Root
	entries             EntryStore
	summaries           SummarySource
	workspaceExtraction *workspaceExtraction
	summarize           Summarizer
	log                 *zap.Logger
	loc                 *time.Location
}

// Open anchors only the user-maintained long-term memory directory. Automatic
// memory lives exclusively in the configured OpenViking instance.
func Open(workspace string, entries EntryStore, summaries SummarySource, summarize Summarizer, log *zap.Logger) (*Worker, error) {
	if entries == nil {
		return nil, errors.New("OpenViking memory store is required")
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	longTerm, err := openDir(root, "memory", 0700)
	if err != nil {
		return nil, err
	}
	return &Worker{longTerm: longTerm, entries: entries, summaries: summaries, summarize: summarize, log: log, loc: time.Local}, nil
}

// Run extracts immediately and then on each workspace calendar hour.
func (w *Worker) Run(ctx context.Context) {
	if w.workspaceExtraction == nil {
		return
	}
	for ctx.Err() == nil {
		w.drainWorkspace(ctx)
		now := time.Now().In(w.loc)
		next := now.Add(time.Hour - time.Duration(now.Minute())*time.Minute - time.Duration(now.Second())*time.Second - time.Duration(now.Nanosecond()))
		t := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			t.Stop()
		case <-t.C:
		}
	}
}

func (w *Worker) Close() error { return w.longTerm.Close() }

func memoryFailureFields(err error, fields ...zap.Field) []zap.Field {
	return memoryFailureDetails(err, append(fields, zap.String("stage", err.Error()))...)
}

func memoryFailureDetails(err error, fields ...zap.Field) []zap.Field {
	var page *epochPageError
	var summary *summaryRequestError
	var invalid *invalidSummaryError
	switch {
	case errors.As(err, &page):
		fields = append(fields, zap.String("reason", page.reason),
			zap.Int64("after_turn_id", page.afterTurnID), zap.Int64("target_version", page.targetVersion))
	case errors.As(err, &summary):
		fields = append(fields, zap.String("reason", summary.reason))
	case errors.As(err, &invalid):
		fields = append(fields, zap.String("reason", invalid.reason))
	}
	return fields
}

// epochPageError retains only the safe diagnostic fields, never the query error.
type epochPageError struct {
	reason                     string
	afterTurnID, targetVersion int64
}

func (*epochPageError) Error() string { return "read_epoch_turns" }

func newEpochPageError(err error, afterTurnID, targetVersion int64) *epochPageError {
	reason := "query_failed"
	switch {
	case err == nil:
		reason = "unexpected_empty_page"
	case errors.Is(err, context.DeadlineExceeded):
		reason = "query_timeout"
	case errors.Is(err, context.Canceled):
		reason = "query_canceled"
	}
	return &epochPageError{reason: reason, afterTurnID: afterTurnID, targetVersion: targetVersion}
}

type memoryToolCall struct {
	Name      string   `json:"name"`
	Arguments string   `json:"arguments"`
	Result    *string  `json:"result"`
	ImageIDs  []string `json:"image_ids,omitempty"`
}

type memoryStep struct {
	Kind        string           `json:"kind"`
	Text        string           `json:"text,omitempty"`
	ReplyTarget string           `json:"reply_target,omitempty"`
	ImageIDs    []string         `json:"image_ids,omitempty"`
	Calls       []memoryToolCall `json:"calls,omitempty"`
}

type memoryTurn struct {
	ID                int64        `json:"id"`
	User              string       `json:"user,omitempty"`
	Assistant         string       `json:"assistant,omitempty"`
	ReplyTarget       string       `json:"reply_target,omitempty"`
	ImageIDs          []string     `json:"image_ids,omitempty"`
	RetrievedImageIDs []string     `json:"retrieved_image_ids,omitempty"`
	Steps             []memoryStep `json:"steps,omitempty"`
	Unfinished        bool         `json:"unfinished"`
	New               bool         `json:"new"`
}

type dailyInput struct {
	PreviousSummary string       `json:"previous_summary,omitempty"`
	ExistingDaily   string       `json:"existing_daily"`
	Turns           []memoryTurn `json:"turns"`
}

// summaryRequestError retains a fixed diagnostic reason, not the backend error.
type summaryRequestError struct{ reason string }

func (*summaryRequestError) Error() string { return "summary_request" }

func newSummaryRequestError(err error) *summaryRequestError {
	reason := "unknown"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		reason = "request_timeout"
	case errors.Is(err, context.Canceled):
		reason = "request_canceled"
	case errors.Is(err, codex.ErrLoginRequired):
		reason = "codex_login_required"
	case errors.Is(err, conversation.ErrCompactionInputTooLarge):
		reason = "input_too_large"
	}
	return &summaryRequestError{reason: reason}
}

// invalidSummaryError retains only a fixed reason for rejecting model output.
type invalidSummaryError struct{ reason string }

func (*invalidSummaryError) Error() string { return "invalid_summary" }

func (w *Worker) requestWithImages(ctx context.Context, kind string, payload any, summarizeImages func(context.Context, string, []string) (string, error), imageIDs ...string) ([]string, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode memory input: %w", err)
	}
	request, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	var result string
	if len(imageIDs) != 0 {
		if summarizeImages == nil {
			return nil, newSummaryRequestError(conversation.ErrImageSummaryUnavailable)
		}
		result, err = summarizeImages(request, string(b), imageIDs)
	} else {
		result, err = w.summarize(request, kind, string(b))
	}
	if err != nil {
		return nil, newSummaryRequestError(err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return decodeEntries(result)
}
