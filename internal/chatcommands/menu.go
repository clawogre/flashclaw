package chatcommands

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/model/codex"
	"flashclaw/internal/turnprogress"
)

type ModelSource interface {
	conversation.TopicModelResolver
	DefaultModelRef() string
	ModelProviders() []string
	ModelCatalog(context.Context, string) ([]model.CatalogEntry, bool, error)
}

type UsageSource interface {
	ModelProviders() []string
	ProviderUsage(context.Context, string) (model.AccountUsage, error)
}

const MenuLifetime = 5 * time.Minute

type Action struct {
	Label string
	Kind  string
	Value string
	Page  int
}

func ProvidersFor(source interface{ ModelProviders() []string }, kind string) []Action {
	var choices []Action
	for _, id := range source.ModelProviders() {
		choices = append(choices, Action{Label: ProviderLabel(source, id), Kind: kind, Value: id})
	}
	return choices
}

func CurrentModel(source ModelSource, ref string) string {
	mode := "固定选择"
	unavailable := ""
	if ref == "" {
		ref, mode = source.DefaultModelRef(), "跟随全局默认"
	} else if _, err := source.ResolveTopicModel(ref); err != nil {
		unavailable = "\n所选模型不可用，请使用 /models 重选。"
	}
	return "当前模型（" + mode + "）\n" + LimitLabel(ref, 400) + unavailable
}

func Catalog(ctx context.Context, source ModelSource, id string) (string, []Action) {
	load, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	entries, cached, err := source.ModelCatalog(load, id)
	heading := "供应商 " + LimitLabel(ProviderLabel(source, id), 400)
	if catalog, ok := source.(interface{ ModelCatalogNeedsDisclaimer(string) bool }); ok && catalog.ModelCatalogNeedsDisclaimer(id) {
		heading += "\n目录未验证当前账号或档位能否调用这些模型。"
	}
	live, _ := source.(interface{ LiveModelCatalog(string) bool })
	if err != nil {
		if errors.Is(err, codex.ErrProxyAuthentication) || live != nil && live.LiveModelCatalog(id) {
			_, detail := turnprogress.ModelTurnErrorDetails(err)
			if detail == "" {
				detail = "模型暂时没能给出答复。"
			}
			heading += "\n" + detail
		} else {
			heading += "\n自动发现失败。"
		}
		if cached {
			heading += "已合并上次发现的目录。"
		}
	}
	if len(entries) == 0 {
		heading += "\n此供应商没有可选的对话模型。"
		if err == nil {
			heading += "目录为空，或目录中的模型不支持对话。"
		}
	}
	var choices []Action
	for _, entry := range entries {
		label := LimitLabel(entry.ID, 48)
		if entry.Chat == model.ChatUnknown {
			label += " · 对话能力未知"
		}
		if entry.Stale {
			label += " · 非最新"
		}
		choices = append(choices, Action{Label: label, Kind: "fixed", Value: id + "/" + entry.ID})
	}
	return heading, choices
}

var ErrResolveChoice = errors.New("cannot resolve the selected model")

func ValidateFixed(ctx context.Context, source ModelSource, ref string) error {
	if validator, ok := source.(interface {
		ValidateTopicModelChoice(context.Context, string) error
	}); ok {
		load, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if err := validator.ValidateTopicModelChoice(load, ref); err != nil {
			return err
		}
	}
	if _, err := source.ResolveTopicModel(ref); err != nil {
		return ErrResolveChoice
	}
	return nil
}

func ProviderLabel(source any, id string) string {
	if named, ok := source.(interface{ ProviderLabel(string) string }); ok {
		return named.ProviderLabel(id)
	}
	return id
}

func LimitLabel(text string, maxRunes int) string {
	text = strings.Map(func(r rune) rune {
		if !unicode.IsGraphic(r) || unicode.IsSpace(r) {
			return ' '
		}
		return r
	}, text)
	for i := range text {
		if maxRunes == 0 {
			return text[:i] + "…"
		}
		maxRunes--
	}
	return text
}
