// Package memory consolidates conversation epochs into workspace Markdown.
package memory

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/diskfifo"
	"flashclaw/internal/model/codex"
	"flashclaw/internal/texttokens"
)

const (
	requestBudget      = 1 << 20
	requestTokenBudget = 180_000
	outputBudget       = 24 << 10
	pageSize           = 16
	maxHourlyItems     = 512
	maxDepth           = 100_000
	noChange           = "NO_CHANGE"
	blockPrefix        = "<!-- flashclaw-memory:"
)

var errTooLarge = errors.New("memory input exceeds local request budget")

type Source interface {
	Epoch(context.Context, int64) (conversation.Epoch, error)
	EpochTurns(context.Context, conversation.Epoch, int64, int) ([]conversation.StoredTurn, error)
}

// EpochJob binds a local epoch and its progress writer to one database.
type EpochJob struct {
	Feishu            bool
	ID                int64
	Source            Source
	Advance           func(context.Context, int64, int64) error
	DailyCommit       func(context.Context, int64) (string, error)
	RecordDailyCommit func(context.Context, int64, string) error
}

// WithAdditionalEpochs supplies persistent work discovered outside the legacy
// Telegram FIFO. Each yielded job is valid until the iterator resumes.
func WithAdditionalEpochs(pending func(context.Context, int) iter.Seq[EpochJob]) Option {
	return func(w *Worker) { w.pending = pending }
}

// WithoutTelegramQueue leaves both legacy FIFO files and their cursors alone.
func WithoutTelegramQueue() Option {
	return func(w *Worker) { w.skipQueue = true }
}

type Summarizer func(context.Context, string, string) (string, error)

type Option func(*Worker)

// WithDailyImageSummarizer enables attachments for daily extraction only.
func WithDailyImageSummarizer(summarize func(context.Context, string, []string) (string, error)) Option {
	return func(w *Worker) { w.summarizeDailyImages = summarize }
}

// WithTextCounter selects the counter for the model receiving memory requests.
func WithTextCounter(count texttokens.Counter) Option {
	return func(w *Worker) { w.countText = count }
}

type Worker struct {
	files                *os.Root
	longTerm             *os.Root
	rollupState          RollupState
	workspaceRollups     *workspaceRollups
	workspaceExtraction  *workspaceExtraction
	firstDay, firstWeek  time.Time
	queue                *diskfifo.Queue
	skipQueue            bool
	pending              func(context.Context, int) iter.Seq[EpochJob]
	in                   chan int64
	dropped              atomic.Uint64
	source               Source
	advance              func(context.Context, int64, int64) error
	countText            texttokens.Counter
	summarize            Summarizer
	summarizeDailyImages func(context.Context, string, []string) (string, error)
	log                  *zap.Logger
	loc                  *time.Location
}

// Open initializes the local workspace queues.
func Open(workspace, dataDir string, source Source, advance func(context.Context, int64, int64) error, summarize Summarizer, log *zap.Logger, opts ...Option) (_ *Worker, err error) {
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil, err
	}
	defer root.Close()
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
	var data *os.Root
	if dataDir == "" {
		data, err = openDir(root, "data", 0700)
	} else {
		data, err = os.OpenRoot(dataDir)
	}
	if err != nil {
		return nil, err
	}
	defer data.Close()
	if dataDir != "" {
		files, err = openDir(data, "memory", 0700)
		if err != nil {
			return nil, err
		}
		defer func() {
			if err != nil {
				_ = files.Close()
			}
		}()
	}
	w := &Worker{files: files, longTerm: longTerm, in: make(chan int64, 256), source: source, advance: advance, summarize: summarize, log: log, loc: time.Local}
	for _, opt := range opts {
		opt(w)
	}
	if !w.skipQueue {
		const queueName = "memory-epochs"
		w.queue, err = diskfifo.Open(data, queueName, diskfifo.Config{
			MaxBytesPerFile: 64 << 20, MinMessage: 8, MaxMessage: 8, SyncEvery: 128, SyncTimeout: time.Second,
		}, diskfifo.DiagnosticLogger(log, queueName))
		if err != nil {
			return nil, err
		}
	}
	return w, nil
}

func (w *Worker) Notify(id int64) {
	select {
	case w.in <- id:
	default:
		w.dropped.Add(1)
	}
}

// Run owns rollups and extraction. The independent producer can keep accepting
// IDs while the model is busy. Call Close only after Run has returned.
func (w *Worker) Run(ctx context.Context) {
	var wg sync.WaitGroup
	if w.queue != nil {
		wg.Go(func() { w.produce(ctx) })
	}
	defer wg.Wait()
	w.rollups(ctx, civilDay(time.Now().In(w.loc)))
	if w.workspaceExtraction != nil {
		w.drainWorkspace(ctx)
	}
	for ctx.Err() == nil {
		now := time.Now().In(w.loc)
		next := now.Add(time.Hour - time.Duration(now.Minute())*time.Minute - time.Duration(now.Second())*time.Second - time.Duration(now.Nanosecond()))
		t := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			t.Stop()
		case <-t.C:
			w.rollups(ctx, civilDay(time.Now().In(w.loc)))
			if w.workspaceExtraction != nil {
				w.drainWorkspace(ctx)
			} else {
				w.drain(ctx)
			}
		}
	}
}

func (w *Worker) Close() error {
	var splitErr error
	if w.files != w.longTerm {
		splitErr = w.longTerm.Close()
	}
	var queueErr error
	if w.queue != nil {
		queueErr = w.queue.Close()
	}
	return errors.Join(splitErr, queueErr, w.files.Close())
}

func (w *Worker) produce(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	report := func() {
		if n := w.dropped.Swap(0); n != 0 {
			w.log.Error("Memory notifications dropped", zap.String("stage", "buffer_full"), zap.Uint64("count", n))
		}
	}
	defer report()
	for {
		select {
		case <-ctx.Done():
			if n := len(w.in); n != 0 {
				w.log.Error("Memory notifications left in buffer", zap.Int("count", n))
			}
			return
		case <-tick.C:
			report()
		case id := <-w.in:
			b := binary.LittleEndian.AppendUint64(nil, uint64(id))
			if w.queue.Depth() >= maxDepth || w.queue.Put(b) != nil {
				w.log.Error("Memory notification dropped", zap.String("stage", "disk_enqueue"), zap.Int64("epoch_id", id))
			}
		}
	}
}

func (w *Worker) drain(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	var queued int
	if w.queue != nil {
		queued = int(min(w.queue.Depth(), maxHourlyItems))
	}
	var next func() (EpochJob, bool)
	if w.pending != nil {
		var stop func()
		next, stop = iter.Pull(w.pending(ctx, maxHourlyItems))
		defer stop()
	}
	preferAdditional := false
	for remaining := maxHourlyItems; remaining > 0 && ctx.Err() == nil; {
		if next != nil && (preferAdditional || queued == 0) {
			job, ok := next()
			if !ok {
				next = nil
				continue
			}
			w.process(ctx, job)
			remaining--
			preferAdditional = false
			continue
		}
		if queued == 0 {
			return
		}
		if w.takeTelegram(ctx) {
			queued--
			remaining--
		} else {
			queued = 0
		}
		preferAdditional = true
	}
}

func (w *Worker) takeTelegram(ctx context.Context) bool {
	readCtx, stop := context.WithTimeout(ctx, time.Second)
	b, err := w.queue.Take(readCtx)
	stop()
	if err != nil {
		if ctx.Err() == nil && w.queue.Depth() > 0 {
			w.log.Error("Memory disk queue read timed out")
		}
		return false
	}
	if len(b) != 8 || int64(binary.LittleEndian.Uint64(b)) <= 0 {
		w.log.Error("Invalid memory epoch notification")
		return true
	}
	w.process(ctx, w.telegramJob(int64(binary.LittleEndian.Uint64(b))))
	return true
}

func (w *Worker) telegramJob(id int64) EpochJob {
	return EpochJob{ID: id, Source: w.source, Advance: w.advance}
}

func (w *Worker) process(ctx context.Context, job EpochJob) {
	if err := w.extractJob(ctx, job, civilDay(time.Now().In(w.loc))); err != nil {
		fields := []zap.Field{zap.Int64("epoch_id", job.ID)}
		if job.Feishu {
			fields = append(fields, zap.String("source", "feishu"))
		}
		w.log.Error("Memory extraction failed", memoryFailureFields(err, fields...)...)
	}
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

func (w *Worker) extract(ctx context.Context, id int64, day time.Time) error {
	return w.extractJob(ctx, w.telegramJob(id), day)
}

func (w *Worker) extractJob(ctx context.Context, job EpochJob, day time.Time) error {
	read, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	e, err := job.Source.Epoch(read, job.ID)
	if err != nil {
		return errors.New("read_epoch")
	}
	if e.CurrentVersion == e.MemoryVersion {
		return nil
	}
	if err := w.recoverPendingDaily(ctx, job, &e); err != nil {
		return err
	}
	if e.CurrentVersion == e.MemoryVersion {
		return nil
	}
	name := day.Format(time.DateOnly) + ".md"
	daily, err := readText(w.files, name, unlimitedMemoryRead)
	if err != nil {
		return stage("read_daily", err)
	}
	marker := dailyMarker(job.ID, e.CurrentVersion)
	input := dailyInput{PreviousSummary: e.Summary, ExistingDaily: daily}
	var imageIDs []string
	for pos := e.BaseThroughID; pos < e.CurrentVersion; {
		rows, err := job.Source.EpochTurns(read, e, pos, pageSize)
		if err != nil || len(rows) == 0 {
			return newEpochPageError(err, pos, e.CurrentVersion)
		}
		for _, row := range rows {
			if row.ID <= pos || row.ID > e.CurrentVersion {
				return errors.New("invalid_epoch_turn_order")
			}
			t := memoryTurn{ID: row.ID, User: row.User, Assistant: row.Assistant, ReplyTarget: row.MemoryReplyTarget, Unfinished: row.Unfinished(), New: row.ID > max(e.MemoryVersion, e.OwnedAfterID)}
			if err := conversation.ValidateImageIDs(row.ImageIDs); err != nil {
				return newSummaryRequestError(err)
			}
			t.ImageIDs = row.ImageIDs
			imageIDs = append(imageIDs, t.ImageIDs...)
			t.RetrievedImageIDs = row.RetrievedImageIDs()
			imageIDs = append(imageIDs, t.RetrievedImageIDs...)
			input.Turns = append(input.Turns, t)
			pos = row.ID
		}
	}
	cancel()
	if job.Feishu && len(imageIDs) != 0 {
		return errors.New("unexpected_source_images")
	}
	addition, err := w.request(ctx, "day", input, imageIDs...)
	if err != nil {
		return err
	}
	if addition != "" {
		if job.RecordDailyCommit != nil {
			record, stop := context.WithTimeout(ctx, 2*time.Second)
			err := job.RecordDailyCommit(record, job.ID, day.Format(time.DateOnly))
			stop()
			if err != nil {
				return errors.New("record_daily_commit")
			}
		}
		if err := appendBlock(w.files, name, marker, addition); err != nil {
			return errors.New("append_daily")
		}
	}
	return job.advanceMemoryVersion(ctx, e.CurrentVersion)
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

func (w *Worker) request(ctx context.Context, kind string, payload any, imageIDs ...string) (string, error) {
	return w.requestWithImages(ctx, kind, payload, w.summarizeDailyImages, imageIDs...)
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
