package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"

	"flashclaw/internal/conversation"
	"flashclaw/internal/promptmenu"
	"flashclaw/internal/storage/sqlite"
)

func incognitoCard(menu sqlite.IncognitoMenu, page int, info string) string {
	plain := func(text string) map[string]string { return map[string]string{"tag": "plain_text", "content": text} }
	heading := promptmenu.Heading
	if menu.Confirmed {
		heading = promptmenu.Confirmed
	}
	elements := []map[string]any{{"tag": "div", "text": plain(heading + info)}}
	for _, button := range promptmenu.Buttons(menu, page) {
		elements = append(elements, map[string]any{"tag": "button", "type": "default", "text": plain(button.Label),
			"behaviors": []any{map[string]any{"type": "callback", "value": map[string]string{"incognito": button.Data}}}})
	}
	result, _ := json.Marshal(map[string]any{"schema": "2.0", "config": map[string]bool{"update_multi": true}, "body": map[string]any{"elements": elements}})
	return string(result)
}

func (b bot) sendIncognitoMenu(ctx context.Context, in incoming, key conversation.Key, info string) error {
	menu, err := b.scoped.History.IncognitoMenu(ctx, key)
	if err != nil {
		return err
	}
	req, cancel := context.WithTimeout(ctx, sdkRequestTimeout)
	defer cancel()
	if b.menus == nil || b.menus.send == nil {
		return errors.New("incognito card sender unavailable")
	}
	_, err = b.menus.send(req, in, "incognito_"+menu.Token, incognitoCard(menu, 0, info))
	return err
}

func (b bot) cardCallback(q *inbox) func(context.Context, *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error) {
	normal := b.menus.callback(q, b.questions)
	return func(ctx context.Context, evt *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error) {
		if evt == nil || evt.Event == nil || evt.Event.Action == nil || evt.Event.Action.Value["incognito"] == nil {
			return normal(ctx, evt)
		}
		return b.handleIncognitoCallback(ctx, evt), nil
	}
}

func (b bot) handleIncognitoCallback(ctx context.Context, evt *callback.CardActionTriggerEvent) *callback.CardActionTriggerResponse {
	warning := func(text string) *callback.CardActionTriggerResponse {
		return &callback.CardActionTriggerResponse{Toast: &callback.Toast{Type: "warning", Content: text}}
	}
	invalid := "此按钮已失效，请查看最新选项。"
	if !validCardAction(b.cfg, evt) {
		return warning(invalid)
	}
	e := evt.Event
	data, _ := e.Action.Value["incognito"].(string)
	token, revision, page, action, ok := promptmenu.Parse(data)
	if !ok || !messageID.MatchString(e.Context.OpenMessageID) {
		return warning(invalid)
	}
	scope := feishuScope{AppID: b.cfg.AppID, UserOpenID: b.cfg.UserOpenID, ChatID: e.Context.OpenChatID, ChatKind: "p2p"}
	if slices.Contains(b.cfg.GroupChatIDs, scope.ChatID) {
		scope.ChatKind = "group"
	}
	if !b.authorizes(scope) {
		return warning(invalid)
	}
	req, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	identity := feishuIdentity(scope)
	menu, err := b.storage.ChangeIncognito(req, identity, b.authorizeIdentity, token, revision, action)
	response := &callback.CardActionTriggerResponse{}
	switch {
	case err == nil:
	case errors.Is(err, sqlite.ErrPromptUnavailable):
		response = warning("所选提示词已不可用，请重新选择。")
	case errors.Is(err, sqlite.ErrStalePromptSelection):
		response = warning(invalid)
		menu, _ = b.storage.CurrentIncognito(req, identity, b.authorizeIdentity, token)
	default:
		return warning("暂时无法保存提示词选择，请重试。")
	}
	if menu.Token != "" {
		response.Card = &callback.Card{Type: "raw", Data: json.RawMessage(incognitoCard(menu, page, ""))}
	}
	return response
}
