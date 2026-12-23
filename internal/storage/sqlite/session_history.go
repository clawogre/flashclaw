package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/db"
)

// TextHistory binds the conversation engine's history to one authorized
// native identity. The engine key is only a guard against misrouting a call.
type TextHistory struct {
	store            *Store
	scope            Scope
	key              conversation.Key
	identity         Identity
	authorize        Authorize
	excluded         bool
	workspaceDir     string
	incognitoBase    func(channel string) string
	promptChanged    func() <-chan struct{}
	runTickerCommand conversation.TickerCommandRunner
}

var _ conversation.ContextStore = (*TextHistory)(nil)

var _ conversation.TopicModelStore = (*TextHistory)(nil)

// BindTextHistory prepares the history used by a serial conversation.Session.
// The owner must recover persisted running work before accepting turns.
func (s *Store) BindTextHistory(ctx context.Context, identity Identity, displayName *string,
	key conversation.Key, authorize Authorize, memoryExcluded bool) (*TextHistory, error) {
	scope, err := s.Resolve(ctx, identity, displayName, authorize)
	if err != nil {
		return nil, err
	}
	return &TextHistory{store: s, scope: scope, key: key, identity: identity, authorize: authorize, excluded: memoryExcluded}, nil
}

func (h *TextHistory) check(ctx context.Context, key conversation.Key) error {
	if h == nil || h.authorize == nil || key != h.key {
		return ErrNotFound
	}
	if err := h.authorize(ctx, h.identity); err != nil {
		return fmt.Errorf("reauthorize conversation history: %w", err)
	}
	return nil
}

// UpdateDisplayName records the title on an authorized native chat update.
func (h *TextHistory) UpdateDisplayName(ctx context.Context, key conversation.Key, name string) error {
	if err := h.check(ctx, key); err != nil {
		return err
	}
	_, err := h.store.Resolve(ctx, h.identity, &name, h.authorize)
	return err
}

// Recover marks interrupted work before this conversation starts serving.
func (h *TextHistory) Recover(ctx context.Context, key conversation.Key) error {
	if err := h.check(ctx, key); err != nil {
		return err
	}
	return h.store.Recover(ctx, h.scope, time.Now())
}

func (h *TextHistory) BeginTurn(ctx context.Context, key conversation.Key, body string) (int64, error) {
	return h.BeginTurnWithReplyTarget(ctx, key, body, "")
}

func (h *TextHistory) BeginTurnWithReplyTarget(ctx context.Context, key conversation.Key, body, target string) (int64, error) {
	return h.begin(ctx, key, body, nil, inputMetadata{ReplyTarget: target})
}

type inputMetadata struct {
	PlatformRestart bool                                 `json:"platform_restart,omitempty"`
	Authored        *conversation.AuthoredInput          `json:"authored,omitempty"`
	ReplyTarget     string                               `json:"reply_target,omitempty"`
	ImageGroup      string                               `json:"image_group,omitempty"`
	NativeReplyID   string                               `json:"native_reply_id,omitempty"`
	TelegramReply   *conversation.TelegramReplyReference `json:"telegram_reply,omitempty"`
}

func sessionInput(body string, metadata inputMetadata, ids []string) Input {
	input := Input{Body: body, ImageIDs: ids}
	if metadata != (inputMetadata{}) {
		input.Metadata, _ = json.Marshal(metadata)
	}
	return input
}

func (h *TextHistory) begin(ctx context.Context, key conversation.Key, body string, ids []string, metadata inputMetadata) (int64, error) {
	if err := h.check(ctx, key); err != nil {
		return 0, err
	}
	if conversation.IsRestartTurn(ctx) {
		metadata.Authored = nil
		metadata.PlatformRestart = true
	} else if metadata.Authored == nil {
		metadata.Authored = conversation.InitialAuthoredInput(ctx)
	}
	return h.store.StartTurn(ctx, h.scope, sessionInput(body, metadata, ids),
		h.excluded || conversation.IsRestartTurn(ctx), time.Now())
}

func (h *TextHistory) BeginUserTurn(ctx context.Context, key conversation.Key, input conversation.UserInput, target string) (int64, error) {
	return h.begin(ctx, key, input.Text, nil, inputMetadata{ReplyTarget: target, TelegramReply: input.TelegramReply, NativeReplyID: input.NativeReplyID, Authored: input.Authored.Provenance()})
}

func (h *TextHistory) BeginImageTurn(ctx context.Context, key conversation.Key, body, target string, ids []string) (int64, error) {
	return h.BeginGroupImageTurn(ctx, key, body, target, ids, "")
}

func (h *TextHistory) BeginGroupImageTurn(ctx context.Context, key conversation.Key, body, target string, ids []string, group string) (int64, error) {
	return h.begin(ctx, key, body, ids, inputMetadata{ReplyTarget: target, ImageGroup: group})
}

func (h *TextHistory) AddUserInputs(ctx context.Context, key conversation.Key, id int64, inputs []conversation.UserInput) error {
	if err := h.check(ctx, key); err != nil {
		return err
	}
	return h.store.write(ctx, func(q *db.Queries) error {
		for _, input := range inputs {
			if err := appendInput(ctx, q, h.scope.id, id, "user", sessionInput(input.Text, inputMetadata{TelegramReply: input.TelegramReply, NativeReplyID: input.NativeReplyID, Authored: input.Authored.Provenance()}, input.ImageIDs)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (h *TextHistory) AddTurnInputs(ctx context.Context, key conversation.Key, id int64, batch string) error {
	if err := h.check(ctx, key); err != nil {
		return err
	}
	return h.store.AppendInput(ctx, h.scope, id, Input{Body: batch})
}

func (h *TextHistory) FinishTurn(ctx context.Context, key conversation.Key, id int64, answer string) error {
	return h.finish(ctx, key, id, "answered", &answer)
}

func (h *TextHistory) FinishSilentTurn(ctx context.Context, key conversation.Key, id int64) error {
	return h.finish(ctx, key, id, "silent", nil)
}

func (h *TextHistory) FinalizeUnfinishedEpochTurn(ctx context.Context, key conversation.Key, id int64) error {
	return h.finish(ctx, key, id, "unfinished", nil)
}

func (h *TextHistory) finish(ctx context.Context, key conversation.Key, id int64, state string, answer *string) error {
	if err := h.check(ctx, key); err != nil {
		return err
	}
	return h.store.FinishTurn(ctx, h.scope, id, state, answer, time.Now())
}

func (h *TextHistory) SaveToolRound(ctx context.Context, key conversation.Key, id int64, body string, calls []conversation.ToolCall) (int64, error) {
	if err := h.check(ctx, key); err != nil {
		return 0, err
	}
	batch := make([]Call, len(calls))
	for i, call := range calls {
		batch[i] = Call{ProviderID: call.ID, Name: call.Name, Arguments: call.Arguments}
	}
	return h.store.AppendToolRound(ctx, h.scope, id, body, batch)
}

func (h *TextHistory) SaveToolResult(ctx context.Context, key conversation.Key, id, roundID int64, position int, output string) error {
	return h.SaveToolResultImages(ctx, key, id, roundID, position, output, nil)
}

func (h *TextHistory) SaveToolResultImages(ctx context.Context, key conversation.Key, id, roundID int64, position int, output string, ids []string) error {
	if err := h.check(ctx, key); err != nil {
		return err
	}
	return h.store.RecordToolResult(ctx, h.scope, id, roundID, int64(position), output, ids)
}

func (h *TextHistory) LoadContext(ctx context.Context, key conversation.Key) (conversation.ContextState, error) {
	if err := h.check(ctx, key); err != nil {
		return conversation.ContextState{}, err
	}
	epoch, err := h.store.ActiveEpoch(ctx, h.scope)
	if err != nil {
		return conversation.ContextState{}, fmt.Errorf("load active epoch: %w", err)
	}
	return conversation.ContextState{
		ThroughID: epoch.BaseThrough, Summary: epoch.Summary, LastID: epoch.StableThrough,
		EpochID: epoch.ID, StableID: epoch.StableThrough,
	}, nil
}

func (h *TextHistory) OldestTurns(ctx context.Context, key conversation.Key, after, through int64, limit int) ([]conversation.StoredTurn, error) {
	return h.turns(ctx, key, after, through, limit, false)
}

func (h *TextHistory) NewestTurns(ctx context.Context, key conversation.Key, after, through int64, limit int) ([]conversation.StoredTurn, error) {
	return h.turns(ctx, key, after, through, limit, true)
}

func (h *TextHistory) turns(ctx context.Context, key conversation.Key, after, through int64, limit int, newest bool) ([]conversation.StoredTurn, error) {
	if err := h.check(ctx, key); err != nil {
		return nil, err
	}
	rows, err := h.store.history(ctx, h.scope, after, through, limit, newest)
	if err != nil {
		return nil, err
	}
	turns := make([]conversation.StoredTurn, 0, len(rows))
	for _, row := range rows {
		turn, err := sessionTurn(row)
		if err != nil {
			return nil, fmt.Errorf("project session history for turn %d: %w", row.ID, err)
		}
		turns = append(turns, turn)
	}
	return turns, nil
}

func sessionTurn(row Turn) (conversation.StoredTurn, error) {
	turn := conversation.StoredTurn{ID: row.ID, State: row.State}
	if row.FinalText != nil {
		turn.Assistant = *row.FinalText
	}
	var body strings.Builder
	firstInput := true
	var inputs []conversation.StoredTurnInput
	var hasFollowUpImages bool
	for _, step := range row.Steps {
		switch step.Kind {
		case "input":
			var metadata inputMetadata
			if step.Source == "user" && len(step.Metadata) != 0 {
				if err := json.Unmarshal(step.Metadata, &metadata); err != nil {
					return conversation.StoredTurn{}, err
				}
			}
			if firstInput {
				firstInput = false
				turn.MemoryReplyTarget = metadata.ReplyTarget
				turn.ImageIDs, turn.ImageGroupID = step.ImageIDs, metadata.ImageGroup
			} else if len(step.ImageIDs) != 0 {
				hasFollowUpImages = true
			}
			if body.Len() != 0 {
				body.WriteString("\n\n")
			}
			text := step.Body
			if metadata.TelegramReply != nil {
				text = (conversation.UserInput{Text: text, TelegramReply: metadata.TelegramReply}).ModelText()
			}
			body.WriteString(text)
			inputs = append(inputs, conversation.StoredTurnInput{Text: text, ImageIDs: step.ImageIDs, ImageGroupID: metadata.ImageGroup, AfterToolRounds: len(turn.ToolRounds)})
		case "tool_round":
			round := conversation.StoredToolRound{Text: step.Body, InputBytes: body.Len()}
			for _, call := range step.Calls {
				round.Calls = append(round.Calls, conversation.RecordedToolCall{
					ID: call.ProviderID, Name: call.Name, Arguments: call.Arguments,
					Result:   call.Result,
					ImageIDs: call.ImageIDs,
				})
			}
			turn.ToolRounds = append(turn.ToolRounds, round)
		}
	}
	if hasFollowUpImages {
		turn.Inputs = inputs
	}
	turn.User = body.String()
	return turn, nil
}

func (h *TextHistory) SaveCompaction(ctx context.Context, key conversation.Key, expected conversation.ContextState, through int64, summary string) (bool, error) {
	if err := h.check(ctx, key); err != nil {
		return false, err
	}
	if through <= expected.ThroughID || through > expected.LastID || expected.LastID > expected.StableID {
		return false, nil
	}
	summary, err := conversation.ValidateCompactionSummary(summary)
	if err != nil {
		return false, err
	}
	err = h.store.Compact(ctx, h.scope, expected.EpochID, expected.StableID, through, summary, true, time.Now())
	if errors.Is(err, ErrConflict) {
		return false, nil
	}
	return err == nil, err
}

func (h *TextHistory) ResetContext(ctx context.Context, key conversation.Key) error {
	if err := h.check(ctx, key); err != nil {
		return err
	}
	return h.store.Reset(ctx, h.scope, time.Now())
}

func (h *TextHistory) TopicModel(ctx context.Context, key conversation.Key) (string, string, error) {
	if err := h.check(ctx, key); err != nil {
		return "", "", err
	}
	settings, err := h.store.Settings(ctx, h.scope)
	if err != nil || settings.Model == nil {
		return "", "", err
	}
	return *settings.Model, settings.Effort, nil
}

func (h *TextHistory) SetTopicModel(ctx context.Context, key conversation.Key, model, effort string) error {
	if err := h.check(ctx, key); err != nil {
		return err
	}
	var ref *string
	if model != "" {
		ref = &model
	}
	return h.store.SetModel(ctx, h.scope, ref, effort)
}

func (h *TextHistory) SessionID(ctx context.Context, key conversation.Key) (string, error) {
	if err := h.check(ctx, key); err != nil {
		return "", err
	}
	return h.store.sessionID(ctx, h.scope)
}
