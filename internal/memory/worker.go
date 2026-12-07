// Package memory extracts shared conversation history into workspace Markdown.
package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model/codex"
	"flashclaw/internal/texttokens"
)

const (
	requestBudget      = 1 << 20
	requestTokenBudget = 180_000
	outputBudget       = 24 << 10
	pageSize           = 16
	maxHourlyItems     = 512
	noChange           = "NO_CHANGE"
	blockPrefix        = "<!-- flashclaw-memory:"
)

var errTooLarge = errors.New("memory input exceeds local request budget")

type Summarizer func(context.Context, string, string) (string, error)

type Option func(*Worker)

// WithTextCounter selects the counter for the model receiving memory requests.
func WithTextCounter(count texttokens.Counter) Option {
	return func(w *Worker) { w.countText = count }
}

type Worker struct {
	files               *os.Root
	periodParent        *os.Root
	longTerm            *os.Root
	workspaceRollups    *workspaceRollups
	workspaceExtraction *workspaceExtraction
	firstDay, firstWeek time.Time
	countText           texttokens.Counter
	summarize           Summarizer
	log                 *zap.Logger
	loc                 *time.Location
}

// Open opens the Markdown directories. ActivateWorkspaceMemory configures the
// shared store and authorized scope discovery before Run.
func Open(workspace, dataDir string, summarize Summarizer, log *zap.Logger, opts ...Option) (_ *Worker, err error) {
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil, err
	}
	periodParent := root
	defer func() {
		if err != nil || periodParent != root {
			_ = root.Close()
		}
	}()
	longTerm, err := openDir(root, "memory", 0700)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = longTerm.Close()
		}
	}()
	files := longTerm
	if dataDir != "" {
		data, err := os.OpenRoot(dataDir)
		if err != nil {
			return nil, err
		}
		defer func() {
			if err != nil {
				_ = data.Close()
			}
		}()
		files, err = openDir(data, "memory", 0700)
		if err != nil {
			return nil, err
		}
		periodParent = data
	}
	w := &Worker{files: files, periodParent: periodParent, longTerm: longTerm, summarize: summarize, log: log, loc: time.Local}
	for _, opt := range opts {
		opt(w)
	}
	return w, nil
}

// Run processes workspace rollups and extraction immediately and on each hour.
// Call Close only after Run has returned.
func (w *Worker) Run(ctx context.Context) {
	if w.workspaceExtraction == nil {
		return
	}
	for ctx.Err() == nil {
		w.rollups(ctx, civilDay(time.Now().In(w.loc)))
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

// Close releases the Markdown directories.
func (w *Worker) Close() error {
	var splitErr error
	if w.files != w.longTerm {
		splitErr = w.longTerm.Close()
	}
	return errors.Join(splitErr, w.files.Close(), w.periodParent.Close())
}

// openPeriods reopens the generated Markdown directory beneath its anchored parent.
func (w *Worker) openPeriods(create bool) (*os.Root, error) {
	if create {
		return openDir(w.periodParent, "memory", 0700)
	}
	return openExistingDir(w.periodParent, "memory", true)
}

func memoryFailureFields(err error, fields ...zap.Field) []zap.Field {
	fields = append(fields, zap.String("stage", err.Error()))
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

type memoryTurn struct {
	ID                int64    `json:"id"`
	User              string   `json:"user"`
	Assistant         string   `json:"assistant,omitempty"`
	ReplyTarget       string   `json:"reply_target,omitempty"`
	ImageIDs          []string `json:"image_ids,omitempty"`
	RetrievedImageIDs []string `json:"retrieved_image_ids,omitempty"`
	Unfinished        bool     `json:"unfinished"`
	New               bool     `json:"new"`
}

type dailyInput struct {
	PreviousSummary string       `json:"previous_summary,omitempty"`
	ExistingDaily   string       `json:"existing_daily"`
	Turns           []memoryTurn `json:"turns"`
}

func estimateRequestTokens(body []byte) int {
	ascii, other := 0, 0
	for _, r := range string(body) {
		if r < 128 {
			ascii++
		} else {
			other++
		}
	}
	return (ascii+3)/4 + other
}

func (w *Worker) requestTokens(body []byte) int64 {
	if tokens, ok := texttokens.Count(w.countText, string(body)); ok {
		return tokens
	}
	return int64(estimateRequestTokens(body))
}

func stage(name string, err error) error {
	if errors.Is(err, errTooLarge) {
		return errTooLarge
	}
	return errors.New(name)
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

func (w *Worker) request(ctx context.Context, kind string, payload any) (string, error) {
	return w.requestWithImages(ctx, kind, payload, nil)
}

func (w *Worker) requestWithImages(ctx context.Context, kind string, payload any, summarizeImages func(context.Context, string, []string) (string, error), imageIDs ...string) (string, error) {
	b, err := json.Marshal(payload)
	if kind != "day" && (err != nil || len(b) > requestBudget || w.requestTokens(b) > requestTokenBudget) {
		return "", errTooLarge
	}
	if err != nil {
		return "", fmt.Errorf("encode memory input: %w", err)
	}
	request, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	var result string
	if len(imageIDs) != 0 {
		if summarizeImages == nil {
			return "", newSummaryRequestError(conversation.ErrImageSummaryUnavailable)
		}
		result, err = summarizeImages(request, string(b), imageIDs)
	} else {
		result, err = w.summarize(request, kind, string(b))
	}
	if err != nil {
		return "", newSummaryRequestError(err)
	}
	result = strings.TrimSpace(result)
	if result == noChange {
		return "", nil
	}
	switch {
	case result == "":
		return "", &invalidSummaryError{reason: "empty_after_trim"}
	case len(result) > outputBudget:
		return "", &invalidSummaryError{reason: "output_too_large"}
	case strings.Contains(result, blockPrefix):
		return "", &invalidSummaryError{reason: "reserved_block_marker"}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return result, nil
}
