package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/turnprogress"
)

const (
	progressInterval = time.Second
	progressTimeout  = 3 * time.Second
)

type progressCards struct {
	create      func(context.Context, string, string, int, string) (string, error)
	update      func(context.Context, string, string) error
	createTimer func(context.Context, string, string, string) (string, error)
}

// sealedCard is a full card waiting for its own message. A required card is
// a follow-up notice the user must see; the others are overflow segments of a
// reasoning summary, which may be abandoned once the flush budget expires.
type sealedCard struct {
	content  string
	required bool
}

type progressHistory struct {
	mu              sync.Mutex
	lines           []string
	header          string
	sealed          []sealedCard
	segment         int
	units           int
	summaries       int
	waitingForClaim bool
	receipt         conversation.RecoveryProgress
	// required marks the open card: rotate turns it into a required sealed
	// card, so a follow-up notice is never confused with summary overflow.
	required bool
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
	h.lines, h.units = turnprogress.AppendVisible(h.lines, h.units, turnprogress.Timestamp(at, line))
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
func (h *progressHistory) appendSummary(at time.Time, text string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	budget := h.bodyBudget()
	for _, entry := range turnprogress.SummaryEntriesWithin(text, budget) {
		line := turnprogress.Timestamp(at, entry)
		units := turnprogress.UTF16Units(line)
		if len(h.lines) != 0 && h.units+1+units > budget {
			h.sealed = append(h.sealed, sealedCard{content: h.contentLocked(), required: h.required})
			h.required = false
			h.receipt = conversation.RecoveryProgress{}
			h.lines, h.units = nil, 0
		}
		h.lines, h.units = turnprogress.AppendVisible(h.lines, h.units, line)
	}
}

func (h *progressHistory) contentLocked() string {
	if h.header == "" {
		return strings.Join(h.lines, "\n")
	}
	lines, units := h.lines, h.units
	budget := turnprogress.MaxUTF16 - turnprogress.UTF16Units(h.header) - 1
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

func (h *progressHistory) appendTickers(at time.Time, events []conversation.TickerEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, event := range events {
		h.waitingForClaim = false
		h.lines, h.units = turnprogress.AppendVisible(h.lines, h.units, turnprogress.TickerEntry(at, event, event.Announced, true))
	}
}

func (h *progressHistory) snapshot() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.content()
}

func (h *progressHistory) content() string {
	if h.header == "" {
		return strings.Join(h.lines, "\n")
	}
	lines, units := h.lines, h.units
	budget := turnprogress.MaxUTF16 - turnprogress.UTF16Units(h.header) - 1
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
	// The card being sealed carries the follow-up notice so far; the card
	// opened below only carries later progress and stays abandonable.
	h.sealed = append(h.sealed, sealedCard{content: h.content(), required: true})
	h.required = false
	h.receipt = conversation.RecoveryProgress{}
	h.header = turnprogress.Timestamp(at, "↪️ 已接入补充")
	h.lines, h.units, h.summaries = nil, 0, 0
}

func (h *progressHistory) next() (segment int, card sealedCard, sealed bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.sealed) == 0 {
		return h.segment, sealedCard{content: h.content(), required: h.required}, false
	}
	segment, card = h.segment, h.sealed[0]
	h.sealed[0] = sealedCard{}
	h.sealed = h.sealed[1:]
	h.segment++
	return segment, card, true
}

func (h *progressHistory) acknowledged() conversation.RecoveryProgress {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.receipt
}

func (b bot) startProgressHistory(ctx context.Context, chat, key string, history *progressHistory, timer bool) (context.Context, func(string), func() conversation.RecoveryProgress) {
	if b.cards == nil {
		return ctx, func(string) {}, func() conversation.RecoveryProgress { return conversation.RecoveryProgress{} }
	}

	workerCtx, cancel := context.WithCancel(ctx)
	finished := make(chan struct{})
	done := make(chan struct{})
	// stopAbandonable ends dispatch of summary overflow cards; required cards
	// are still delivered. drained is closed once no overflow card is left.
	stopAbandonable := make(chan struct{})
	drained := make(chan struct{})
	abandoned := make(chan int, 1)
	go func() {
		defer close(done)
		b.runProgress(workerCtx, chat, key, history, finished, stopAbandonable, drained, abandoned, timer)
	}()

	observed := turnprogress.Observe(ctx,
		func(text string) {
			at := time.Now()
			history.mu.Lock()
			if history.summaries == turnprogress.MaxSummaryLines {
				history.mu.Unlock()
				return
			}
			history.summaries++
			history.mu.Unlock()
			history.appendSummary(at, text)
		},
		func(text string) {
			history.append(time.Now(), turnprogress.ToolRoundTextLine(text), false)
		},
		func(name, detail string) {
			history.append(time.Now(), turnprogress.ToolActivityLine(name, detail), false)
		},
		func(event conversation.CompactionProgress) {
			history.append(time.Now(), turnprogress.CompactionLine(event), false)
		},
	)
	return observed, func(reason string) {
			if ctx.Err() == nil {
				history.append(time.Now(), turnprogress.SilentCompletionLine(reason), false)
			}
		}, func() conversation.RecoveryProgress {
			close(finished)
			defer cancel()
			// A long summary can seal many overflow cards and each card request
			// has its own timeout. Waiting for all of them would delay the final
			// reply in proportion to the summary length, so their dispatch is
			// stopped after one budget. Follow-up notice cards are not overflow
			// and are still delivered, as they were before the budget existed.
			budget := turnprogress.FinishTimeout
			if deadline, ok := ctx.Deadline(); ok {
				// Leave time for the final send even if a card request stalls.
				budget = min(budget, time.Until(deadline)/2)
			}
			wait := time.NewTimer(budget)
			defer wait.Stop()
			select {
			case <-done:
			case <-ctx.Done():
			case <-wait.C:
				close(stopAbandonable)
			}
			// The worker must stop before the acknowledgment is handed over:
			// a card write that completes afterwards could replace the receipt
			// the lane is about to persist, or edit a card that shutdown has
			// already reused for its own notice.
			<-done
			if unsent := <-abandoned; unsent != 0 {
				b.logger.Warn("Feishu progress cards abandoned after the flush budget",
					zap.Int("unsent_cards", unsent), zap.Duration("budget", budget))
			}
			// Stop timer writes before handing the last acknowledgment to the lane.
			cancel()
			return history.acknowledged()
		}
}

// runProgress delivers the history's cards until the turn finishes. When
// stopAbandonable is closed it stops dispatching summary overflow cards,
// counts the ones it skipped, and closes drained. Follow-up notice cards are
// delivered regardless. It sends the abandoned count to abandoned before
// returning.
func (b bot) runProgress(ctx context.Context, chat, key string, history *progressHistory, finished <-chan struct{}, stopAbandonable <-chan struct{}, drained chan<- struct{}, abandoned chan<- int, timer bool) {
	// Use one worker per turn. Reports only update the bounded history in memory.
	tick := time.NewTicker(progressInterval)
	defer tick.Stop()
	var id, shown string
	var active int
	var failed bool
	var unsent int
	drainReported := false
	defer func() { abandoned <- unsent }()
	publish := func(parent context.Context, content string) error {
		request, cancel := context.WithTimeout(parent, progressTimeout)
		defer cancel()
		if err := request.Err(); err != nil {
			return err
		}
		if id == "" {
			created, err := b.cards.create(request, chat, key, active, content)
			if err != nil {
				return err
			}
			id = created
		} else if err := b.cards.update(request, id, content); err != nil {
			return err
		}
		shown = content
		history.mu.Lock()
		// Shutdown and restart may only edit the current segment's card.
		if active == history.segment+len(history.sealed) {
			history.receipt = conversation.RecoveryProgress{MessageID: id, Text: shown}
		}
		history.mu.Unlock()
		return nil
	}

	for {
		finishing := true
		select {
		case <-finished:
		case <-ctx.Done():
		case <-tick.C:
			finishing = false
		}
		// Prefer the final snapshot to a refresh when both are ready.
		select {
		case <-finished:
			finishing = true
		default:
		}
		// Stopping overflow dispatch applies from the next card on; a card
		// whose request already started is allowed to complete.
		stopOverflow := false
		select {
		case <-stopAbandonable:
			stopOverflow = true
		default:
		}
		for {
			segment, card, sealed := history.next()
			content := card.content
			if active != segment {
				active, id, shown, failed = segment, "", "", false
			}
			if stopOverflow && !card.required && id == "" {
				// Never started: count it as abandoned instead of sending it.
				if content != "" {
					unsent++
				}
				if !sealed {
					reportDrained(drained, &drainReported)
					return
				}
				continue
			}
			canceled := ctx.Err() != nil
			if !failed && content != "" && content != shown && (!canceled || (!timer && id != "")) {
				request := ctx
				if (finishing || canceled) && !timer {
					if conversation.IsShutdown(ctx) {
						return
					}
					request = context.WithoutCancel(ctx)
				}
				if err := publish(request, content); err != nil {
					if finishing || id == "" || ctx.Err() == nil {
						b.logger.Warn("Feishu progress card delivery failed")
						failed = true
					}
				}
			}
			if !sealed {
				reportDrained(drained, &drainReported)
				if finishing || canceled {
					return
				}
				break
			}
		}
		tick.Reset(progressInterval)
	}
}

// reportDrained closes drained once. It is called when no unsent overflow card
// is left, whether because every card was delivered or dispatch was stopped.
func reportDrained(drained chan<- struct{}, reported *bool) {
	if !*reported {
		*reported = true
		close(drained)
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
		if err != nil || !messageID.MatchString(id) || deliveredChat != chat {
			return "", errors.New("the Feishu progress card create failed")
		}
		return id, nil
	}
	return &progressCards{
		createTimer: create,
		create: func(ctx context.Context, chat, key string, segment int, text string) (string, error) {
			id, err := create(ctx, chat, progressKey("progress:"+key, segment), text)
			if err == nil && id == key {
				return "", errors.New("the Feishu progress card receipt matches the source message")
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
	for attempt := range 2 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Use the raw response so a text/plain 429 retains its status and headers.
		resp, err := api.Patch(ctx, path, body, larkcore.AccessTokenTypeTenant)
		if resp == nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			break
		}
		var result struct {
			Code *int `json:"code"`
		}
		hasCode := json.Unmarshal(resp.RawBody, &result) == nil && result.Code != nil
		if err == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 && hasCode && *result.Code == 0 {
			return nil
		}
		rateLimited := resp.StatusCode == http.StatusTooManyRequests ||
			(hasCode && (*result.Code == 230020 || *result.Code == 99991400))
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
		create: func(ctx context.Context, _, _ string, segment int, content string) (string, error) {
			if _, err := b.bindTickers(ctx, mapping.Key, scope); err != nil {
				return "", err
			}
			if err := ctx.Err(); err != nil {
				return "", err
			}
			return b.cards.createTimer(ctx, scope.ChatID, progressKey("timer-progress:"+turnID, segment), content)
		},
		update: func(ctx context.Context, id, content string) error {
			if ctx.Err() != nil || !b.matchesAuthorizedScope(ctx, mapping.Key, scope) {
				return errors.New("timer progress can no longer be delivered")
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			return b.cards.update(ctx, id, content)
		},
	}
}
