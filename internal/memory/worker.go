// Package memory consolidates conversation epochs into workspace Markdown.
package memory

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/nsqio/go-diskqueue"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/model/codex"
	"git.wolfogre.com/clawogre/flashclaw/internal/texttokens"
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
	state                *os.Root
	lock                 *os.File
	queue                diskqueue.Interface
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

// Open takes exclusive ownership of the local workspace queue until Close.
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
	stateParent := data
	queuePrefix := filepath.Join(workspace, "data")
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
		stateParent, err = openDir(data, "queue", 0700)
		if err != nil {
			return nil, err
		}
		defer stateParent.Close()
		queuePrefix = filepath.Join(dataDir, "queue")
	}
	state, err := openDir(stateParent, "memory", 0700)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = state.Close()
		}
	}()
	lock, err := state.OpenFile("worker.lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = lock.Close()
		}
	}()
	info, err := lock.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("invalid memory lock file")
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, fmt.Errorf("lock workspace memory: %w", err)
	}
	qd, err := openDir(state, "queue", 0700)
	if err != nil {
		return nil, err
	}
	defer qd.Close()
	for _, dir := range []*os.Root{state, qd} {
		info, err := dir.Stat(".")
		if err != nil || info.Mode().Perm()&0077 != 0 {
			return nil, errors.New("memory state directory must be private")
		}
	}
	list, err := listDir(qd)
	if err != nil {
		return nil, err
	}
	for _, item := range list {
		if !item.Type().IsRegular() {
			return nil, errors.New("nonregular file in memory queue")
		}
	}
	abs, err := filepath.Abs(queuePrefix)
	if err != nil {
		return nil, err
	}
	q := diskqueue.New("epochs", filepath.Join(abs, "memory", "queue"), 1<<20, 8, 8, 128, time.Second, func(level diskqueue.LogLevel, _ string, _ ...any) {
		if level >= diskqueue.WARN {
			log.Error("Memory disk queue error", zap.String("level", level.String()))
		}
	})
	w := &Worker{files: files, longTerm: longTerm, state: state, lock: lock, queue: q, in: make(chan int64, 256), source: source, advance: advance, summarize: summarize, log: log, loc: time.Local}
	for _, opt := range opts {
		opt(w)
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
	wg.Go(func() { w.produce(ctx) })
	defer wg.Wait()
	w.rollups(ctx, civilDay(time.Now().In(w.loc)))
	for ctx.Err() == nil {
		now := time.Now().In(w.loc)
		next := now.Add(time.Hour - time.Duration(now.Minute())*time.Minute - time.Duration(now.Second())*time.Second - time.Duration(now.Nanosecond()))
		t := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			t.Stop()
		case <-t.C:
			w.rollups(ctx, civilDay(time.Now().In(w.loc)))
			w.drain(ctx)
		}
	}
}

func (w *Worker) Close() error {
	var splitErr error
	if w.files != w.longTerm {
		splitErr = w.longTerm.Close()
	}
	return errors.Join(splitErr, w.queue.Close(), w.files.Close(), w.state.Close(), w.lock.Close())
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
	for remaining := min(w.queue.Depth(), maxHourlyItems); remaining > 0 && ctx.Err() == nil; remaining-- {
		var b []byte
		timeout := time.NewTimer(time.Second)
		select {
		case b = <-w.queue.ReadChan():
			timeout.Stop()
		case <-timeout.C:
			if w.queue.Depth() > 0 {
				w.log.Error("Memory disk queue read timed out")
			}
			return
		case <-ctx.Done():
			timeout.Stop()
			return
		}
		if len(b) != 8 || int64(binary.LittleEndian.Uint64(b)) <= 0 {
			w.log.Error("Invalid memory epoch notification")
			continue
		}
		id := int64(binary.LittleEndian.Uint64(b))
		if err := w.extract(ctx, id, civilDay(time.Now().In(w.loc))); err != nil {
			w.log.Error("Memory extraction failed", memoryFailureFields(err, zap.Int64("epoch_id", id))...)
		}
	}
}

func memoryFailureFields(err error, fields ...zap.Field) []zap.Field {
	fields = append(fields, zap.String("stage", err.Error()))
	var page *epochPageError
	var summary *summaryRequestError
	switch {
	case errors.As(err, &page):
		fields = append(fields, zap.String("reason", page.reason),
			zap.Int64("after_turn_id", page.afterTurnID), zap.Int64("target_version", page.targetVersion))
	case errors.As(err, &summary):
		fields = append(fields, zap.String("reason", summary.reason))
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
	read, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	e, err := w.source.Epoch(read, id)
	if err != nil {
		return errors.New("read_epoch")
	}
	if e.CurrentVersion == e.MemoryVersion {
		return nil
	}
	if err := w.recoverPendingDaily(ctx, id, &e); err != nil {
		return err
	}
	if e.CurrentVersion == e.MemoryVersion {
		return nil
	}
	name := day.Format(time.DateOnly) + ".md"
	daily, err := readText(w.files, name, requestBudget)
	if err != nil {
		return stage("read_daily", err)
	}
	marker := dailyMarker(id, e.CurrentVersion)
	pending := false
	if !hasBlock(daily, marker) {
		input := dailyInput{PreviousSummary: e.Summary, ExistingDaily: daily}
		base, err := json.Marshal(input)
		if err != nil || len(base) > requestBudget {
			return errTooLarge
		}
		used := len(base)
		tokens := w.requestTokens(base)
		if tokens > requestTokenBudget {
			return errTooLarge
		}
		var imageIDs []string
		for pos := e.BaseThroughID; pos < e.CurrentVersion; {
			rows, err := w.source.EpochTurns(read, e, pos, pageSize)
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
				part, err := json.Marshal(t)
				used += len(part) + 1
				if err != nil || used > requestBudget {
					return errTooLarge
				}
				// Count each serialized turn and allow one token for its separator.
				tokens += w.requestTokens(part) + 1
				if tokens > requestTokenBudget {
					return errTooLarge
				}
				input.Turns = append(input.Turns, t)
				pos = row.ID
			}
		}
		cancel()
		addition, err := w.request(ctx, "day", input, imageIDs...)
		if err != nil {
			return err
		}
		if addition != "" {
			if err := w.savePendingDaily(id, name, e.CurrentVersion); err != nil {
				return errors.New("save_pending_daily")
			}
			if err := appendDailyBlock(w.files, name, marker, addition); err != nil {
				return errors.New("append_daily")
			}
			pending = true
		}
	}
	if err := w.advanceMemoryVersion(ctx, id, e.CurrentVersion); err != nil {
		return err
	}
	if pending {
		return w.removePendingDaily(id)
	}
	return nil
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

func (w *Worker) requestTokens(body []byte) int {
	if w.countText != nil {
		if tokens, ok := w.countText(string(body)); ok {
			return int(tokens)
		}
	}
	return estimateRequestTokens(body)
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

func (w *Worker) request(ctx context.Context, kind string, payload any, imageIDs ...string) (string, error) {
	b, err := json.Marshal(payload)
	if err != nil || len(b) > requestBudget || w.requestTokens(b) > requestTokenBudget {
		return "", errTooLarge
	}
	request, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	var result string
	if len(imageIDs) != 0 {
		if w.summarizeDailyImages == nil {
			return "", newSummaryRequestError(conversation.ErrImageSummaryUnavailable)
		}
		result, err = w.summarizeDailyImages(request, string(b), imageIDs)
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
	if result == "" || len(result) > outputBudget || strings.Contains(result, blockPrefix) {
		return "", errors.New("invalid_summary")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return result, nil
}
