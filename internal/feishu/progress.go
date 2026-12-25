package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/turnprogress"
)

const (
	progressInterval = time.Second
	progressTimeout  = 3 * time.Second
)

type progressCards struct {
	beforeCreate func(context.Context) error
	beforeUpdate func(context.Context) error
	create       func(context.Context, string, string, int, string) (string, error)
	update       func(context.Context, string, string) error
	createTimer  func(context.Context, string, string, string) (string, error)
}

type progressCardReceiptError struct {
	reason, id, chat string
}

func (e *progressCardReceiptError) Error() string {
	if e.reason == "source_message_reused" {
		return "the Feishu progress card receipt matches the source message"
	}
	return "the Feishu progress card create failed"
}

// A card is optional only if it was opened to continue a summary after an
// overflow. The first card of a turn or follow-up batch is not optional.
type progressCard struct {
	summaryRefs []servicelog.PublicSummary
	content     string
	overflow    bool
	followUp    bool
	terminal    string
}

type progressHistory struct {
	summaryRefs     []servicelog.PublicSummary
	summaryStopped  bool
	mu              sync.Mutex
	lines           []string
	header          string
	sealed          []progressCard
	segment         int
	units           int
	summaries       int
	waitingForClaim bool
	receipt         conversation.RecoveryProgress
	overflow        bool // whether the open card was created by a summary split
	terminal        string
	hasProtected    bool
}

func (h *progressHistory) append(at time.Time, line string, summary bool) {
	if line == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.waitingForClaim {
		return
	}
	if !summary {
		line = turnprogress.SingleLine(line)
	}
	h.appendLocked(turnprogress.Timestamp(at, line), summary, false)
}

// bodyBudget is the UTF-16 width available for timestamped body lines in the
// current card. A follow-up header reserves its own width and its separating
// newline, so summary entries must be laid out against this smaller budget up
// front instead of being clipped again during final serialization.
func (h *progressHistory) bodyBudget() int {
	budget := turnprogress.MaxUTF16
	if h.header != "" {
		budget -= turnprogress.UTF16Units(h.header) + 1
	}
	return budget
}

// appendSummary preserves a complete source summary across physical progress
// cards. Splitting happens here, under the lock, because only the current card
// knows whether a follow-up header reduces its body budget. Each timestamped
// entry fits the current body budget, so sealing never relies on serialization
// trimming to make room.
func (h *progressHistory) appendSummary(at time.Time, text string, ref servicelog.PublicSummary) (segment, budget int, reason string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	budget = h.bodyBudget()
	if h.summaryStopped {
		return 0, budget, "worker_stopped"
	}
	entries := turnprogress.SummaryEntriesWithin(text, budget)
	if len(entries) == 0 {
		if turnprogress.SummaryEntry(text) == "" {
			return 0, budget, "empty_preview"
		}
		return 0, budget, "page_budget"
	}
	for _, entry := range entries {
		h.appendLocked(turnprogress.Timestamp(at, entry), true, false)
		if ref.Enabled() {
			h.summaryRefs = append(h.summaryRefs, ref)
		}
	}
	return h.segment + len(h.sealed), budget, ""
}

// The ordinary progress window may roll, but never roll a summary or an
// exit notice out of its page. The terminal line also must not clip when a follow-up header is present.
func (h *progressHistory) appendLocked(line string, summary, terminal bool) {
	units := turnprogress.UTF16Units(line)
	if len(h.lines) != 0 {
		units += h.units + 1
	}
	if units > h.bodyBudget() && (summary || h.hasProtected || terminal) {
		h.sealLocked()
		h.overflow = summary
		if !summary {
			// Only summary continuation pages retain their previous framing.
			h.header = ""
		}
	}
	h.lines, h.units = turnprogress.AppendVisible(h.lines, h.units, line)
	h.hasProtected = h.hasProtected || summary
	if terminal {
		h.terminal = line
	}
}

func (h *progressHistory) appendShellCompletion(at time.Time, event conversation.ShellCompletion) {
	line := turnprogress.ShellCompletionLine(event)
	if line == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.appendLocked(turnprogress.Timestamp(at, line), false, false)
	// Keep an exit visible even if later tool activity or a terminal reason
	// would otherwise roll it out of the current card.
	h.hasProtected = true
	h.overflow = false // a page carrying an exit is not optional summary overflow
}

func (h *progressHistory) appendTickers(at time.Time, events []conversation.TickerEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, event := range events {
		h.waitingForClaim = false
		h.appendLocked(turnprogress.TickerEntry(at, event, event.Announced, true), false, false)
	}
}

func (h *progressHistory) snapshot() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.contentLocked()
}

func (h *progressHistory) contentLocked() string {
	if h.header == "" {
		return strings.Join(h.lines, "\n")
	}
	lines, units := h.lines, h.units
	budget := h.bodyBudget()
	for units > budget && len(lines) > 1 {
		units -= turnprogress.UTF16Units(lines[0]) + 1
		lines = lines[1:]
	}
	body := turnprogress.LimitLine("", strings.Join(lines, "\n"), budget)
	if body == "" {
		return h.header
	}
	return h.header + "\n" + body
}

// Seal the old body before accepting progress for the persisted follow-up batch.
func (h *progressHistory) rotate(at time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.waitingForClaim {
		return
	}
	h.sealLocked()
	h.header = turnprogress.Timestamp(at, "↪️ 已接入补充")
	h.summaries = 0
	h.overflow = false
}

func (h *progressHistory) completeSilently(at time.Time, reason string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.waitingForClaim {
		return
	}
	h.appendLocked(turnprogress.Timestamp(at, turnprogress.SilentCompletionLine(reason)), false, true)
}

func (h *progressHistory) sealLocked() {
	h.sealed = append(h.sealed, h.currentCardLocked())
	h.receipt = conversation.RecoveryProgress{}
	h.lines, h.units, h.terminal, h.hasProtected = nil, 0, "", false
	h.summaryRefs = nil
}

func (h *progressHistory) currentCardLocked() progressCard {
	return progressCard{summaryRefs: slices.Clone(h.summaryRefs), content: h.contentLocked(), overflow: h.overflow, followUp: h.header != "" && !h.overflow, terminal: h.terminal}
}

func (h *progressHistory) next() (segment int, card progressCard, sealed bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.sealed) == 0 {
		return h.segment, h.currentCardLocked(), false
	}
	segment, card = h.segment, h.sealed[0]
	h.sealed[0] = progressCard{}
	h.sealed = h.sealed[1:]
	h.segment++
	return segment, card, true
}

// Stop accepting summary reports and take the pending page metadata without
// altering message content or recovery receipts. Log after releasing the lock.
func (h *progressHistory) stopSummaryReports() (int, []progressCard) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.summaryStopped = true
	pages := slices.Clone(h.sealed)
	pages = append(pages, progressCard{summaryRefs: h.summaryRefs, overflow: h.overflow})
	return h.segment, pages
}

func logProgressSummaryDelivery(card progressCard, segment, from int, outcome, operation, reason, id string, details ...zap.Field) {
	for _, ref := range card.summaryRefs[min(from, len(card.summaryRefs)):] {
		ref.Log("delivery", outcome, append([]zap.Field{zap.String("channel", "feishu"), zap.Int("page", segment),
			zap.Bool("overflow_page", card.overflow), zap.String("delivery_operation", operation),
			zap.String("reason", reason), zap.String("message_id", id)}, details...)...)
	}
}

func (h *progressHistory) acknowledged() conversation.RecoveryProgress {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.receipt
}

type progressSource struct {
	messageID  string
	shellJobID string
}

func (s progressSource) key() string {
	if s.shellJobID != "" {
		return "shell_completion\x00" + s.shellJobID
	}
	return s.messageID
}

func (b bot) startProgressHistory(ctx context.Context, chat, key string, history *progressHistory, timer bool) (context.Context, func(string), func(func()) conversation.RecoveryProgress) {
	return b.startProgressHistoryFor(ctx, chat, progressSource{messageID: key}, history, timer)
}

func (b bot) startProgressHistoryFor(ctx context.Context, chat string, source progressSource, history *progressHistory, timer bool) (context.Context, func(string), func(func()) conversation.RecoveryProgress) {
	if b.cards == nil {
		return ctx, func(string) {}, func(deliverFinal func()) conversation.RecoveryProgress {
			if deliverFinal != nil {
				deliverFinal()
			}
			return conversation.RecoveryProgress{}
		}
	}

	timerWrites, cancelTimerWrites := context.WithCancel(ctx)
	finishBy := make(chan time.Time, 1)
	done := make(chan struct{})
	var abandoned int
	go func() {
		defer close(done)
		abandoned = b.runProgress(ctx, timerWrites, chat, source, history, finishBy, timer)
	}()

	observed := turnprogress.Observe(ctx, nil,
		func(text string) {
			history.append(time.Now(), turnprogress.ToolRoundTextLine(text), false)
		},
		func(name, detail string) {
			history.append(time.Now(), turnprogress.ToolActivityLine(name, detail), false)
		},
		func(name, args string) {
			history.append(time.Now(), turnprogress.InvalidToolCallLine(name, args), false)
		},
		func(event conversation.CompactionProgress) {
			history.append(time.Now(), turnprogress.CompactionLine(event), false)
		},
	)
	observed = conversation.WithPublicSummarySink(observed, func(text string, ref servicelog.PublicSummary) {
		at := time.Now()
		history.mu.Lock()
		if history.summaries == turnprogress.MaxSummaryLines {
			history.mu.Unlock()
			ref.Log("presentation", "skipped", zap.String("channel", "feishu"), zap.String("reason", "summary_line_cap"), zap.Int("limit", turnprogress.MaxSummaryLines))
			return
		}
		history.summaries++
		history.mu.Unlock()
		segment, budget, reason := history.appendSummary(at, text, ref)
		if reason != "" {
			ref.Log("presentation", "skipped", zap.String("channel", "feishu"), zap.String("reason", reason), zap.Int("budget_utf16", budget))
			return
		}
		ref.Log("presentation", "queued", zap.String("channel", "feishu"), zap.Int("page", segment), zap.Time("event_at", at))
	})

	return observed, func(reason string) {
			if ctx.Err() == nil {
				history.completeSilently(time.Now(), reason)
			}
		}, func(deliverFinal func()) conversation.RecoveryProgress {
			defer cancelTimerWrites()
			budget := turnprogress.FinishTimeout
			if deadline, ok := ctx.Deadline(); ok {
				budget = min(budget, time.Until(deadline)/2)
			}
			finishBy <- time.Now().Add(budget)
			if timer && deliverFinal != nil {
				// Start the pending post within the budget even if a progress
				// write is still in flight. Follow-up notices can finish independently.
				wait := time.NewTimer(budget)
				defer wait.Stop()
				select {
				case <-done:
				case <-wait.C:
					cancelTimerWrites()
				case <-ctx.Done():
				}
				deliverFinal()
				deliverFinal = nil
			}
			// Join every in-flight write before recovery can reuse its receipt.
			<-done
			if deliverFinal != nil {
				deliverFinal()
			}
			if abandoned != 0 {
				b.logger.Warn("Feishu progress cards abandoned after the flush budget",
					zap.Int("unsent_cards", abandoned), zap.Duration("budget", budget))
			}
			return history.acknowledged()
		}
}

func (b bot) runProgress(ctx, timerWrites context.Context, chat string, source progressSource, history *progressHistory, finishBy <-chan time.Time, timer bool) (unsent int) {
	// Use one worker per turn. Reports only update the in-memory history.
	tick := time.NewTicker(progressInterval)
	defer tick.Stop()
	var id, shown string
	var active, confirmedSummaries, settledSummaries int
	var attempted, failed bool
	var deadline time.Time
	var detached progressCard
	var hasDetached bool
	exitReason := func() string {
		switch {
		case conversation.IsShutdown(ctx):
			return "service_shutdown"
		case ctx.Err() != nil:
			return "context_ended"
		default:
			return "progress_finished"
		}
	}
	defer func() {
		segment, pages := history.stopSummaryReports()
		reason := exitReason()
		if hasDetached {
			logProgressSummaryDelivery(detached, active, settledSummaries, "skipped", "", reason, id)
		}
		for i, page := range pages {
			if segment+i == active {
				logProgressSummaryDelivery(page, active, settledSummaries, "skipped", "", reason, id)
			} else {
				logProgressSummaryDelivery(page, segment+i, 0, "skipped", "", reason, "")
			}
		}
	}()
	publish := func(parent context.Context, segment int, content string, start func()) (skipReason string, err error) {
		request, cancel := context.WithTimeout(parent, progressTimeout)
		defer cancel()
		if err := request.Err(); err != nil {
			return "context_ended", err
		}
		preflight := b.cards.beforeCreate
		if id != "" {
			preflight = b.cards.beforeUpdate
		}
		if preflight != nil {
			if err := preflight(request); err != nil {
				if request.Err() != nil {
					return "context_ended", err
				}
				if timer {
					return "timer_scope_unavailable", err
				}
				return "scope_authorization_failed", err
			}
		}
		start()
		if id == "" {
			created, err := b.cards.create(request, chat, source.key(), segment, content)
			if err != nil {
				return "", err
			}
			id = created
		} else if err := b.cards.update(request, id, content); err != nil {
			return "", err
		}
		shown = content
		history.mu.Lock()
		// Shutdown and restart may only edit the current segment's card.
		if active == history.segment+len(history.sealed) {
			history.receipt = conversation.RecoveryProgress{MessageID: id, Text: shown}
		}
		history.mu.Unlock()
		return "", nil
	}

	for {
		select {
		case deadline = <-finishBy:
		case <-ctx.Done():
		case <-tick.C:
		}
		for {
			// Finish may arrive while a refresh is already delivering cards.
			// Check it before each new snapshot and the budget before each send.
			select {
			case deadline = <-finishBy:
			default:
			}
			if conversation.IsShutdown(ctx) {
				return unsent
			}
			canceled := ctx.Err() != nil
			finishing := !deadline.IsZero() || canceled
			segment, card, sealed := history.next()
			if active != segment {
				active, id, shown, attempted, failed = segment, "", "", false, false
				confirmedSummaries, settledSummaries = 0, 0
			}
			detached, hasDetached = card, sealed
			deliverySegment := segment
			logDelivery := func(from int, outcome, operation, reason string, details ...zap.Field) {
				logProgressSummaryDelivery(card, segment, from, outcome, operation, reason, id, append([]zap.Field{zap.String("expected_chat_id", chat)}, details...)...)
			}
			if failed {
				logDelivery(settledSummaries, "skipped", "", "page_delivery_failed")
				settledSummaries = len(card.summaryRefs)
			}
			if card.overflow && !deadline.IsZero() && !time.Now().Before(deadline) {
				if !attempted && card.content != "" && !canceled {
					unsent++
				}
				// If the terminal line is already visible, leave the card alone.
				// Otherwise send just that line, with its own message key.
				logDelivery(settledSummaries, "skipped", "", "finish_budget_expired")
				settledSummaries = len(card.summaryRefs)
				card.summaryRefs = card.summaryRefs[:min(confirmedSummaries, len(card.summaryRefs))]
				card.content = ""
				if card.terminal != "" && !strings.HasSuffix(shown, card.terminal) {
					card.content = card.terminal
					deliverySegment++
					id, shown, failed = "", "", false
				}
			}
			if !failed && card.content != "" && card.content != shown && (!canceled || (!timer && id != "")) {
				request := ctx
				optionalTimerWrite := timer && !card.followUp && card.terminal == ""
				if optionalTimerWrite {
					request = timerWrites
				}
				if finishing && !timer {
					if conversation.IsShutdown(ctx) {
						return unsent
					}
					request = context.WithoutCancel(ctx)
				}
				logCardDelivery := func(outcome, operation, reason string, details ...zap.Field) {
					fields := []zap.Field{zap.String("expected_chat_id", chat), zap.Int("page", deliverySegment),
						zap.String("message_id", id), zap.String("delivery_operation", operation), zap.String("outcome", outcome), zap.String("reason", reason)}
					if source.messageID != "" {
						fields = append(fields, zap.String("source_message_id", source.messageID))
					}
					if source.shellJobID != "" {
						fields = append(fields, zap.String("job_id", source.shellJobID))
					}
					servicelog.Debug(ctx, "Feishu progress card delivery", append(fields, details...)...)
					logDelivery(confirmedSummaries, outcome, operation, reason, details...)
				}
				attempted = true
				operation := "send"
				if id != "" {
					operation = "edit"
					request = withCardPatchObserver(request, func(attempt int, outcome string, status int, apiCode *int) {
						logCardDelivery(outcome, "edit_patch", "", cardPatchFields(attempt, status, apiCode)...)
					})
				}
				settledSummaries = max(settledSummaries, len(card.summaryRefs))
				skipReason, err := publish(request, deliverySegment, card.content, func() {
					logCardDelivery("attempted", operation, "")
				})
				if err != nil {
					if skipReason != "" {
						logCardDelivery("not_attempted", operation, skipReason)
					} else {
						reason := "receipt_unavailable"
						var fields []zap.Field
						if receipt, ok := errors.AsType[*progressCardReceiptError](err); ok {
							reason = receipt.reason
							if messageID.MatchString(receipt.id) {
								fields = append(fields, zap.String("receipt_message_id", receipt.id))
							}
							if chatID.MatchString(receipt.chat) {
								fields = append(fields, zap.String("receipt_chat_id", receipt.chat))
							}
						}
						logCardDelivery("unconfirmed", operation, reason, fields...)
					}
					budgetCanceled := optionalTimerWrite && timerWrites.Err() != nil && ctx.Err() == nil
					if !budgetCanceled && (finishing || id == "" || ctx.Err() == nil) {
						b.logger.Warn("Feishu progress card delivery failed")
						failed = true
					}
				} else if id == "" {
					logCardDelivery("unconfirmed", operation, "receipt_unavailable")
				} else {
					logCardDelivery("acknowledged", operation, "")
					confirmedSummaries = len(card.summaryRefs)
				}
			}
			if !sealed {
				if finishing {
					return unsent
				}
				break
			}
			// next removed this sealed page; settle anything it could not send
			// before moving to the next page (for example during cancellation).
			logProgressSummaryDelivery(detached, segment, settledSummaries, "skipped", "", exitReason(), id)
			hasDetached = false
		}
		tick.Reset(progressInterval)
	}
}

var (
	progressTimestamp = regexp.MustCompile(`(?m)^([0-9]{2}:[0-9]{2}:[0-9]{2}) `)
	progressCardTags  = regexp.MustCompile(`(?i)<\s*/?(?:a|link|number_tag|person|raw|img)(?:[\s/>]|$)`)
)

func progressContent(text string) string {
	marked := progressTimestamp.ReplaceAllString(text, "`$1` ")
	markdown := literalFeishuMarkdown(marked, progressCardTags)
	card := map[string]any{
		"schema": "2.0",
		"config": map[string]bool{"update_multi": true},
		"body": map[string][]map[string]string{
			"elements": {{"tag": "markdown", "content": markdown}},
		},
	}
	content, _ := json.Marshal(card)
	return string(content)
}

func newProgressCards(api *lark.Client) *progressCards {
	create := func(ctx context.Context, chat, key, text string) (string, error) {
		id, deliveredChat, err := createMessage(ctx, api, chat, key, "interactive", progressContent(text))
		var reason string
		switch {
		case err != nil:
			reason = "receipt_unavailable"
		case !messageID.MatchString(id):
			reason = "invalid_message_id"
		case deliveredChat == "":
			reason = "receipt_chat_missing"
		case deliveredChat != chat:
			reason = "receipt_chat_mismatch"
		}
		if reason != "" {
			return "", &progressCardReceiptError{reason: reason, id: id, chat: deliveredChat}
		}
		return id, nil
	}
	return &progressCards{
		createTimer: create,
		create: func(ctx context.Context, chat, key string, segment int, text string) (string, error) {
			id, err := create(ctx, chat, progressKey("progress:"+key, segment), text)
			if err == nil && id == key {
				return "", &progressCardReceiptError{reason: "source_message_reused", id: id, chat: chat}
			}
			return id, err
		},
		update: func(ctx context.Context, id, text string) error {
			return updateCard(ctx, api, id, progressContent(text))
		},
	}
}

func progressKey(key string, segment int) string {
	if segment == 0 {
		return key
	}
	return key + ":" + strconv.Itoa(segment)
}

func sendCard(ctx context.Context, api *lark.Client, sourceID, chat, key, content string) (string, error) {
	resp, err := sendReply(ctx, api, sourceID, "interactive", key, content)
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 || resp.Data == nil ||
		!messageID.MatchString(value(resp.Data.MessageId)) || value(resp.Data.MessageId) == sourceID ||
		(chat != "" && value(resp.Data.ChatId) != chat) {
		return "", errors.New("the Feishu card reply failed")
	}
	return value(resp.Data.MessageId), nil
}

func updateCard(ctx context.Context, api *lark.Client, id, content string) error {
	if !messageID.MatchString(id) {
		return errors.New("the Feishu card message ID is invalid")
	}
	path := "/open-apis/im/v1/messages/" + id
	body := map[string]string{"content": content}
	observe, _ := ctx.Value(cardPatchObserverKey{}).(cardPatchObserver)
	for attempt := range 2 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Use the raw response so a text/plain 429 retains its status and headers.
		resp, err := api.Patch(ctx, path, body, larkcore.AccessTokenTypeTenant)
		if resp == nil {
			if observe != nil {
				observe(attempt+1, "no_response", 0, nil)
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			break
		}
		var result struct {
			Code *int `json:"code"`
		}
		hasCode := json.Unmarshal(resp.RawBody, &result) == nil && result.Code != nil
		confirmed := err == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 && hasCode && *result.Code == 0
		rateLimited := resp.StatusCode == http.StatusTooManyRequests ||
			(hasCode && (*result.Code == 230020 || *result.Code == 99991400))
		if observe != nil {
			outcome := "unconfirmed"
			switch {
			case confirmed:
				outcome = "acknowledged"
			case rateLimited:
				outcome = "rate_limited"
			}
			var code *int
			if hasCode {
				code = result.Code
			}
			observe(attempt+1, outcome, resp.StatusCode, code)
		}
		if confirmed {
			return nil
		}
		if attempt > 0 || !rateLimited {
			break
		}
		for _, header := range []string{"Retry-After", "X-RateLimit-Reset"} {
			hint := resp.Header.Get(header)
			if hint == "" {
				continue
			}
			seconds, err := strconv.Atoi(hint)
			if err != nil || seconds < 0 || seconds > 1 {
				return errors.New("the Feishu card retry exceeds its budget")
			}
		}
		select {
		case <-ctx.Done():
			return errors.New("the Feishu card rate-limit retry was canceled")
		case <-time.After(progressInterval):
		}
	}
	return errors.New("the Feishu card update failed")
}

func (b bot) timerProgressCards(mapping feishuMapping, turnID string) *progressCards {
	if b.cards == nil || b.cards.createTimer == nil {
		return nil
	}
	scope := mapping.Scope
	return &progressCards{
		beforeCreate: func(ctx context.Context) error {
			if _, err := b.bindTickers(ctx, mapping.Key, scope); err != nil {
				return err
			}
			return ctx.Err()
		},
		beforeUpdate: func(ctx context.Context) error {
			if ctx.Err() != nil || !b.matchesAuthorizedScope(ctx, mapping.Key, scope) {
				return errors.New("timer progress can no longer be delivered")
			}
			return ctx.Err()
		},
		create: func(ctx context.Context, _, _ string, segment int, content string) (string, error) {
			return b.cards.createTimer(ctx, scope.ChatID, progressKey("timer-progress:"+turnID, segment), content)
		},
		update: b.cards.update,
	}
}
