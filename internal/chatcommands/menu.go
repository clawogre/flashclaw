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
	Efforts []string
	Effort  string
	Label   string
	Kind    string
	Value   string
	Page    int
}

func ProvidersFor(source interface{ ModelProviders() []string }, kind string) []Action {
	var choices []Action
	for _, id := range source.ModelProviders() {
		choices = append(choices, Action{Label: ProviderLabel(source, id), Kind: kind, Value: id})
	}
	return choices
}

func CurrentModel(source ModelSource, ref, effort string) string {
	return currentModel(source, ref, effort, "\n")
}

// ResetModelInfo appends model information without changing a completed reset's result.
func ResetModelInfo(ctx context.Context, source ModelSource, store conversation.TopicModelStore, key conversation.Key) string {
	if source == nil || store == nil {
		return ""
	}
	ref, effort, err := store.TopicModel(ctx, key)
	if err != nil {
		return "\n\n无法读取当前模型选择。"
	}
	return "\n\n" + currentModel(source, ref, effort, "：")
}

func currentModel(source ModelSource, ref, effort, separator string) string {
	mode := "固定选择"
	unavailable := ""
	if ref == "" {
		ref, mode = source.DefaultModelRef(), "跟随全局默认"
		if s, ok := source.(interface{ DefaultReasoningEffort() string }); ok {
			effort = s.DefaultReasoningEffort()
		}
	} else if _, err := source.ResolveTopicModel(ref, effort); err != nil {
		unavailable = "\n所选模型不可用，请使用 /models 重选。"
	}
	if effort == "" {
		effort = "default"
	}
	return "当前模型（" + mode + "）" + separator + LimitLabel(ref, 400) + "\n思考档位：" + LimitLabel(effort, 64) + unavailable
}

func Catalog(ctx context.Context, source ModelSource, id string) (string, []Action) {
	load, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	entries, cached, err := source.ModelCatalog(load, id)
	heading := "供应商 " + LimitLabel(ProviderLabel(source, id), 400)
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
		if arkWithoutIAM(source, id) {
			heading += "\n未配置 IAM AK/SK，无法自动发现模型。请在 models 中填写模型 ID。"
		} else {
			heading += "\n此供应商没有可选模型。"
		}
	}
	var choices []Action
	for _, entry := range entries {
		label := LimitLabel(entry.ID, 48)
		if entry.Stale {
			label += " · 非最新"
		}
		choices = append(choices, Action{Label: label, Kind: "efforts", Value: id + "/" + entry.ID, Efforts: entry.Efforts})
	}
	return heading, choices
}

func EffortMenu(ref string, levels []string, fixedRef, fixedEffort string) (string, []Action) {
	choices := []Action{{Kind: "fixed", Label: "default（使用上游默认值）", Value: ref, Effort: "default"}}
	for _, v := range levels {
		choices = append(choices, Action{Kind: "fixed", Label: v, Value: ref, Effort: v})
	}
	if ref == fixedRef {
		for i, c := range choices {
			if c.Effort == fixedEffort {
				choices[i].Label = "✓ " + c.Label
			}
		}
	}
	return "请选择思考档位：" + LimitLabel(ref, 400), choices
}

func arkWithoutIAM(source any, id string) bool {
	ark, ok := source.(interface{ ArkWithoutIAM(string) bool })
	return ok && ark.ArkWithoutIAM(id)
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
