package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"

	"go.uber.org/zap"

	"flashclaw/internal/busyturn"
	"flashclaw/internal/chatcommands"
	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/servicelog"
)

const (
	menuPageSize    = 12
	maxCommandMenus = 128
)

type commandMenus struct {
	cfg    config.Feishu
	send   func(context.Context, incoming, string, string) (string, error)
	mu     sync.Mutex
	active map[string]*commandMenu
}

type commandMenu struct {
	id, card string
	source   incoming
	expires  time.Time
	heading  string
	choices  []chatcommands.Action
	actions  []chatcommands.Action
	catalog  bool
	used     bool
}

type menuClick struct {
	menu   *commandMenu
	action chatcommands.Action
}

func newCommandMenus(cfg config.Feishu, send func(context.Context, incoming, string, string) (string, error)) *commandMenus {
	return &commandMenus{cfg: cfg, send: send, active: make(map[string]*commandMenu)}
}

func (m *commandMenus) clear(chat string) {
	if m != nil {
		m.mu.Lock()
		delete(m.active, chat)
		m.mu.Unlock()
	}
}

func (m *commandMenus) callback(q *inbox, questions *questions) func(context.Context, *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error) {
	return func(ctx context.Context, evt *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error) {
		if !validCardAction(m.cfg, evt) || evt.Event.Action.Value["menu"] == nil {
			return questions.callback(ctx, q, evt)
		}
		if m.accept(ctx, q, evt) {
			return &callback.CardActionTriggerResponse{}, nil
		}
		return &callback.CardActionTriggerResponse{Toast: &callback.Toast{
			Type: "warning", Content: "此菜单操作不可用，请重新打开菜单。",
		}}, nil
	}
}

func (m *commandMenus) accept(ctx context.Context, q *inbox, evt *callback.CardActionTriggerEvent) bool {
	if !validCardAction(m.cfg, evt) {
		return false
	}
	e := evt.Event
	id, _ := e.Action.Value["menu"].(string)
	index, _ := e.Action.Value["choice"].(string)
	i, err := strconv.Atoi(index)
	m.mu.Lock()
	defer m.mu.Unlock()
	menu := m.active[e.Context.OpenChatID]
	if menu == nil || menu.used || !time.Now().Before(menu.expires) ||
		e.Context.OpenMessageID != menu.card || id != menu.id || err != nil || i < 0 || i >= len(menu.actions) {
		return false
	}
	in := menu.source
	if !allowsScope(m.cfg, scopeFor(m.cfg, in)) || (!in.group && !in.privateAuthorized) {
		return false
	}
	// The source is the authorized user message used in the Reply API call.
	// The bot card and chat come from its receipt, matched against event context.
	in.id = menu.card
	in.menu = &menuClick{menu: menu, action: menu.actions[i]}
	if q.submit(ctx, in) != nil {
		return false
	}
	menu.used = true
	return true
}

func (m *commandMenus) take(click *menuClick) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	menu := click.menu
	if m.active[menu.source.chat] != menu || !menu.used || !time.Now().Before(menu.expires) {
		return false
	}
	delete(m.active, menu.source.chat)
	return true
}

func (b bot) serveMenu(ctx context.Context, in incoming, key conversation.Key) error {
	source := b.telemetry.ModelMenus
	if source == nil || b.menus == nil {
		return b.commandReply(ctx, in, "当前无法打开菜单。")
	}
	menu := commandMenu{source: incoming{chat: in.chat, id: in.id, group: in.group,
		privateAuthorized: in.privateAuthorized, command: in.command}}
	page := 0
	action := chatcommands.Action{Kind: "providers"}
	if in.command == chatcommands.Providers {
		action.Kind = "usage-list"
	}
	if click := in.menu; click != nil {
		if !b.menus.take(click) {
			if in.command == chatcommands.Models {
				servicelog.Debug(ctx, "topic model selection rejected", zap.String("channel", "feishu"), zap.String("chat_id", in.chat),
					zap.String("reason", "invalid_or_stale_menu"))
			}
			return nil
		}
		menu.source = click.menu.source
		action = click.action
	}
	usage, _ := source.(chatcommands.UsageSource)
	switch action.Kind {
	case "page":
		menu.heading, menu.choices, menu.catalog = in.menu.menu.heading, in.menu.menu.choices, in.menu.menu.catalog
		page = action.Page
	case "catalog":
		menu.heading, menu.choices = chatcommands.Catalog(ctx, source, action.Value)
		menu.catalog = true
	case "efforts":
		ref, effort, err := b.scoped.History.TopicModel(ctx, key)
		if err != nil {
			return b.commandReply(ctx, in, "无法读取此聊天的模型选择。")
		}
		menu.heading, menu.choices = chatcommands.EffortMenu(action.Value, action.Efforts, ref, effort)
		menu.catalog = true
	case "usage":
		return b.providerUsage(ctx, in, usage, action.Value)
	case "usage-list":
		if usage != nil {
			menu.choices = chatcommands.ProvidersFor(usage, "usage")
		}
		if len(menu.choices) == 0 {
			return b.commandReply(ctx, in, "没有已配置的供应商。")
		}
		menu.heading = "请选择要查询用量的供应商。"
	case "fixed", "follow", "providers":
		if action.Kind == "fixed" {
			if _, err := source.ResolveTopicModel(action.Value, action.Effort); err != nil {
				servicelog.Debug(ctx, "topic model selection rejected", zap.String("channel", "feishu"), zap.String("chat_id", in.chat),
					zap.String("reason", "model_validation_failed"), zap.String("requested_model_ref", action.Value))
				return b.commandReply(ctx, in, "所选模型不可用，请使用 /models 重选。")
			}
		}
		store := b.scoped.History
		if action.Kind != "providers" {
			if err := store.SetTopicModel(conversation.WithModelChoiceDefault(ctx, source.DefaultModelRef()), key, action.Value, action.Effort); err != nil {
				return b.commandReply(ctx, in, "无法保存此聊天的模型选择。")
			}
		}
		ref, effort, err := store.TopicModel(ctx, key)
		if err != nil {
			return b.commandReply(ctx, in, "无法读取此聊天的模型选择。")
		}
		menu.heading = chatcommands.CurrentModel(source, ref, effort)
		menu.choices = chatcommands.ProvidersFor(source, "catalog")
	}
	return b.menus.show(ctx, &menu, page)
}

func (m *commandMenus) show(ctx context.Context, menu *commandMenu, page int) error {
	m.clear(menu.source.chat)
	switch {
	case menu.catalog:
		menu.actions = append(menu.actions, chatcommands.Action{Label: "返回供应商列表", Kind: "providers"})
	case menu.source.command == chatcommands.Models:
		menu.actions = append(menu.actions, chatcommands.Action{Label: "跟随全局默认", Kind: "follow"})
	}
	first := page * menuPageSize
	last := min(first+menuPageSize, len(menu.choices))
	menu.actions = append(menu.actions, menu.choices[first:last]...)
	if page > 0 {
		menu.actions = append(menu.actions, chatcommands.Action{Label: "上一页", Kind: "page", Page: page - 1})
	}
	if last < len(menu.choices) {
		menu.actions = append(menu.actions, chatcommands.Action{Label: "下一页", Kind: "page", Page: page + 1})
	}
	menu.id = generatedid.New(generatedid.Menu)
	request, cancel := context.WithTimeout(ctx, sdkRequestTimeout)
	defer cancel()
	content := menuContent(menu)
	debugTracker(ctx).SetPhase(busyturn.Send)
	card, err := m.send(request, menu.source, "menu:"+menu.id, content)
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	var oldest *commandMenu
	for chat, active := range m.active {
		if !now.Before(active.expires) {
			delete(m.active, chat)
		} else if oldest == nil || active.expires.Before(oldest.expires) {
			oldest = active
		}
	}
	if len(m.active) >= maxCommandMenus {
		delete(m.active, oldest.source.chat)
	}
	menu.card, menu.expires = card, now.Add(chatcommands.MenuLifetime)
	m.active[menu.source.chat] = menu
	return nil
}

func menuContent(menu *commandMenu) string {
	plain := func(text string) map[string]string {
		return map[string]string{"tag": "plain_text", "content": text}
	}
	elements := []map[string]any{{"tag": "div", "text": plain(menu.heading)}}
	for i, action := range menu.actions {
		elements = append(elements, map[string]any{
			"tag": "button", "type": "default", "text": plain(chatcommands.LimitLabel(action.Label, 64)),
			"behaviors": []any{
				map[string]any{"type": "callback", "value": map[string]string{
					"menu": menu.id, "choice": strconv.Itoa(i),
				}},
			},
		})
	}
	content, _ := json.Marshal(map[string]any{
		"schema": "2.0",
		"config": map[string]bool{"update_multi": true},
		"body":   map[string][]map[string]any{"elements": elements},
	})
	return string(content)
}

func (b bot) providerUsage(ctx context.Context, in incoming, source chatcommands.UsageSource, id string) error {
	if source == nil {
		return b.commandReply(ctx, in, "当前无法查询用量。")
	}
	if studio, ok := source.(interface{ ProviderUsesAIStudio(string) bool }); ok && studio.ProviderUsesAIStudio(id) {
		request, cancel := context.WithTimeout(ctx, sdkRequestTimeout)
		defer cancel()
		post := richText(fmt.Sprintf("[%s](%s)", chatcommands.AIStudioLabel, chatcommands.AIStudioURL))
		debugTracker(ctx).SetPhase(busyturn.Send)
		return b.reply(request, in, post)
	}
	load, cancel := context.WithTimeout(ctx, 15*time.Second)
	lines := chatcommands.ProviderUsageLines(load, source, id)
	cancel()
	heading := "供应商 " + chatcommands.LimitLabel(chatcommands.ProviderLabel(source, id), 100)
	return b.commandReply(ctx, in, heading+"\n"+strings.Join(lines, "\n"))
}
