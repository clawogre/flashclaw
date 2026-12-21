package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.uber.org/zap"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/model/aproxy"
	"flashclaw/internal/model/ark"
	"flashclaw/internal/model/codex"
	"flashclaw/internal/texttokens"
	"flashclaw/internal/tools"
	"flashclaw/internal/workspace"
)

type summaryModel interface {
	conversation.Summarizer
	conversation.ImageSummarizer
	SummarizeMemory(context.Context, string, string) (string, error)
	SummarizeDailyMemoryWithImages(context.Context, string, []string) (string, error)
}

type turnModels struct {
	conversation.Model
	summaryModel
	efforts         map[string][]string
	defaultRef      string
	chatTokenBudget int64
	providers       map[string]configuredProvider
	chat            config.Model
	prompt          string
	registry        *tools.Registry
	logger          *zap.Logger
}

type configuredProvider struct {
	connection     config.Provider
	oauth          *codex.Session
	responsesProxy *codex.LocalProxy
	copilot        *model.CopilotSession
	catalog        *model.Catalog
	gemini         *model.Gemini
	usage          model.UsageQuery
}

func (m turnModels) TextCounter() texttokens.Counter {
	return texttokens.FromModel(m.Model)
}

func (m turnModels) ChatTokenBudget() int64 { return m.chatTokenBudget }

func (m turnModels) DefaultModelRef() string { return m.defaultRef }

func (m turnModels) ModelProviders() []string {
	ids := make([]string, 0, len(m.providers))
	for id := range m.providers {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func (m turnModels) ModelCatalog(ctx context.Context, id string) ([]model.CatalogEntry, bool, error) {
	p, ok := m.providers[id]
	if !ok {
		return nil, false, conversation.ErrTopicModelUnavailable
	}
	if p.copilot != nil {
		entries, err := p.copilot.DiscoverModels(ctx)
		return entries, false, err
	}
	entries, cached, err := p.catalog.List(ctx)
	for i, e := range entries {
		entries[i].Efforts = nil
		if err != nil {
			continue
		}
		entries[i].Efforts, _ = m.selectableLevels(p, e.ID, e.Efforts)
	}
	return entries, cached, err
}

func (m turnModels) selectableLevels(p configuredProvider, name string, advertised []string) ([]string, bool) {
	switch p.connection.Backend {
	case "ark-agent-plan", "openai-compatible", "codex-oauth", "x-proxy", "a-proxy":
	default:
		return nil, true
	}
	key := effortModelKey(name)
	if key == "ark-code-latest" {
		return nil, true
	}
	if advertised == nil {
		var present bool
		advertised, present = m.efforts[key]
		if !present {
			return nil, false
		}
	}
	return menuLevels(advertised, p.connection.APIKey, p.connection.AccessKeyID, p.connection.SecretAccessKey), true
}

// Normalize lookup keys only, never the provider's model ID.
func effortModelKey(id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	if strings.HasSuffix(id, "]") {
		if i := strings.LastIndexByte(id, '['); i > 0 {
			id = id[:i]
		}
	}
	return id
}

func menuLevels(levels []string, secrets ...string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, v := range levels {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "", "default", "none", "minimal", "persistent":
			continue
		}
		if !seen[v] && model.ProviderLabel(v, secrets...) == v {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

func (m turnModels) DefaultReasoningEffort() string { return m.chat.ReasoningEffort }

func (m turnModels) LiveModelCatalog(id string) bool {
	return m.providers[id].copilot != nil
}

func (m turnModels) ProviderUsesAIStudio(id string) bool {
	return m.providers[id].gemini != nil
}

func (m turnModels) ArkWithoutIAM(id string) bool {
	p := m.providers[id].connection
	return p.Backend == "ark-agent-plan" && p.AccessKeyID == ""
}

func (m turnModels) ProviderLabel(id string) string {
	if m.providers[id].copilot != nil {
		return "GitHub Copilot (" + id + ")"
	}
	if m.ProviderUsesAIStudio(id) {
		return "Google Gemini (" + id + ")"
	}
	switch m.providers[id].connection.Backend {
	case "codex-oauth":
		return "ChatGPT (" + id + ")"
	case "x-proxy":
		return "X-Proxy (" + id + ")"
	case "a-proxy":
		return "A-Proxy (" + id + ")"
	case "ark-agent-plan":
		return "Ark Agent Plan (" + id + ")"
	}
	return id
}

func (m turnModels) ProviderUsage(ctx context.Context, id string) (model.AccountUsage, error) {
	query := m.providers[id].usage
	if query == nil {
		return model.AccountUsage{}, model.ErrUsageUnsupported
	}
	return query(ctx)
}

func (m turnModels) ResolveTopicModel(ref, effort string) (conversation.Model, error) {
	id, name, valid := config.SplitModelRef(ref)
	p, found := m.providers[id]
	if p.gemini != nil {
		name = p.gemini.ModelID(name)
		valid = valid && name != ""
	}
	if !valid || !found {
		return nil, conversation.ErrTopicModelUnavailable
	}
	// Fixed selections may be checked against a known list. Global and summary
	// configuration bypass this path, and no inference call fetches a catalog.
	if effort != "" && effort != "default" && p.catalog != nil {
		if levels, current := p.catalog.LatestEfforts(name); current {
			if allowed, known := m.selectableLevels(p, name, levels); known && !slices.Contains(allowed, effort) {
				return nil, fmt.Errorf("%w: %s (%s)", conversation.ErrTopicModelUnavailable, ref, effort)
			}
		}
	}
	params := m.chat
	params.ReasoningEffort = effort
	chat, err := p.newModel(name, params, m.prompt, m.registry, m.logger, m.chatTokenBudget)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", conversation.ErrTopicModelUnavailable, err)
	}
	m.Model = chat
	return fixedTurnModel{m}, nil
}

type fixedTurnModel struct{ turnModels }

func (m fixedTurnModel) Complete(ctx context.Context, messages []conversation.Message) (string, error) {
	reply, err := m.Model.Complete(ctx, messages)
	if errors.Is(err, model.ErrModelNotFound) || errors.Is(err, codex.ErrLoginRequired) {
		return "", fmt.Errorf("%w: %w", conversation.ErrTopicModelUnavailable, err)
	}
	return reply, err
}

func modelsFromConfig(cfg config.Config, prompt string, registry *tools.Registry, logger *zap.Logger, layouts ...workspace.Layout) (turnModels, error) {
	if err := cfg.ValidateModelRefs(); err != nil {
		return turnModels{}, err
	}
	result := turnModels{defaultRef: cfg.Model.Ref, chatTokenBudget: texttokens.ChatBudget(cfg.ChatTokenBudget), chat: cfg.Model, prompt: prompt,
		registry: registry, logger: logger, providers: make(map[string]configuredProvider)}
	result.efforts = cfg.ReasoningEfforts
	var layout workspace.Layout
	if len(layouts) != 0 {
		layout = layouts[0]
	}
	var oauth *codex.Session
	for id, connection := range cfg.Providers {
		provider := configuredProvider{connection: connection}
		if id == "" || strings.TrimSpace(id) != id || strings.Contains(id, "/") {
			return turnModels{}, errors.New("providers IDs must be nonempty and cannot contain '/' or surrounding whitespace")
		}
		switch connection.Backend {
		case "openai-compatible":
			if err := model.ValidateOpenAIConnection(strings.TrimSpace(connection.BaseURL), strings.TrimSpace(connection.APIKey)); err != nil {
				return turnModels{}, fmt.Errorf("providers.%s: %w", id, err)
			}
			provider.catalog = model.NewCatalog(connection.Models, nil)
		case "x-proxy":
			if connection.APIKey != "" || connection.AccessKeyID != "" || connection.SecretAccessKey != "" {
				return turnModels{}, fmt.Errorf("providers.%s: x-proxy does not accept credentials", id)
			}
			proxy, err := codex.NewLocalProxy(connection.BaseURL)
			if err != nil {
				return turnModels{}, fmt.Errorf("providers.%s: %w", id, err)
			}
			provider.responsesProxy = proxy
			provider.usage = proxy.Usage
			provider.catalog = model.NewCatalog(connection.Models, proxy.DiscoverModels)
		case "a-proxy":
			if connection.AccessKeyID != "" || connection.SecretAccessKey != "" {
				return turnModels{}, fmt.Errorf("providers.%s: a-proxy only accepts api_key credentials", id)
			}
			proxy, err := codex.NewAProxy(connection.BaseURL, connection.APIKey)
			if err != nil {
				return turnModels{}, fmt.Errorf("providers.%s: %w", id, err)
			}
			provider.responsesProxy = proxy
			provider.usage = aproxy.Usage
			provider.catalog = model.NewCatalog(connection.Models, proxy.DiscoverModels)
		case "codex-oauth":
			if connection.BaseURL != "" || connection.APIKey != "" {
				return turnModels{}, fmt.Errorf("providers.%s: codex-oauth uses the built-in endpoint and login state", id)
			}
			if oauth == nil {
				var err error
				oauth, err = codexSession(cfg.Codex)
				if err != nil {
					return turnModels{}, fmt.Errorf("providers.%s: %w", id, err)
				}
			}
			provider.oauth = oauth
			provider.usage = oauth.Usage
			provider.catalog = model.NewCatalog(connection.Models, oauth.DiscoverModels)
		case "github-copilot":
			session, err := copilotSession(id, connection, layout)
			if err != nil {
				return turnModels{}, fmt.Errorf("providers.%s: %w", id, err)
			}
			provider.copilot = session
			provider.usage = session.Usage
		case "google-gemini":
			if connection.BaseURL != "" || connection.AccessKeyID != "" || connection.SecretAccessKey != "" {
				return turnModels{}, errors.New("google-gemini accepts api_key and optional models and uses the built-in Developer API endpoint")
			}
			gemini, err := model.NewGemini(connection.APIKey, nil)
			if err != nil {
				return turnModels{}, fmt.Errorf("google-gemini: %w", err)
			}
			if strings.Contains(id, connection.APIKey) {
				return turnModels{}, errors.New("google-gemini provider ID contains credential data")
			}
			var manual []string
			for _, name := range connection.Models {
				if id := gemini.ModelID(name); id != "" {
					manual = append(manual, id)
				}
			}
			provider.gemini = gemini
			provider.catalog = model.NewCatalog(manual, gemini.DiscoverModels)
		case "ark-agent-plan":
			if strings.TrimSpace(connection.APIKey) == "" || strings.ContainsAny(connection.APIKey, "\r\n") {
				return turnModels{}, fmt.Errorf("providers.%s.api_key must be a non-empty single line", id)
			}
			if connection.BaseURL != "" {
				return turnModels{}, fmt.Errorf("providers.%s.base_url: ark-agent-plan uses built-in endpoints", id)
			}
			if connection.AccessKeyID == "" && connection.SecretAccessKey == "" {
				provider.catalog = model.NewCatalog(connection.Models, nil)
				break
			}
			if connection.AccessKeyID == "" || connection.SecretAccessKey == "" {
				return turnModels{}, fmt.Errorf("providers.%s: access_key_id and secret_access_key must be configured together", id)
			}
			for _, field := range []struct{ name, value string }{
				{"access_key_id", connection.AccessKeyID}, {"secret_access_key", connection.SecretAccessKey},
			} {
				if strings.TrimSpace(field.value) == "" || strings.ContainsAny(field.value, "\r\n") {
					return turnModels{}, fmt.Errorf("providers.%s.%s must be a non-empty single line", id, field.name)
				}
			}
			management := ark.NewManagement(strings.TrimSpace(connection.AccessKeyID),
				strings.TrimSpace(connection.SecretAccessKey), strings.TrimSpace(connection.APIKey))
			provider.catalog = model.NewCatalog(connection.Models, management.DiscoverModels)
			provider.usage = management.Usage
		default:
			return turnModels{}, fmt.Errorf("providers.%s.backend must be openai-compatible, codex-oauth, github-copilot, google-gemini, ark-agent-plan, x-proxy or a-proxy", id)
		}
		result.providers[id] = provider
	}
	id, name, _ := config.SplitModelRef(cfg.Model.Ref)
	primary, err := result.providers[id].newModel(name, cfg.Model, prompt, registry, logger, result.chatTokenBudget)
	if err != nil {
		return turnModels{}, fmt.Errorf("model: %w", err)
	}
	summary := primary
	if cfg.SummaryModel != nil {
		id, name, _ = config.SplitModelRef(cfg.SummaryModel.Ref)
		summary, err = result.providers[id].newModel(name, *cfg.SummaryModel, "", nil, logger, result.chatTokenBudget)
		if err != nil {
			return turnModels{}, fmt.Errorf("summary_model: %w", err)
		}
		if m, ok := summary.(*codex.Model); ok {
			summary = m.WithCompactionEffort()
		}
	}
	result.Model, result.summaryModel = primary, summary.(summaryModel)
	return result, nil
}

func (p configuredProvider) newModel(name string, params config.Model, prompt string, registry *tools.Registry, logger *zap.Logger, chatTokenBudget int64) (conversation.Model, error) {
	fallback, err := params.ImageTokenFallback()
	if err != nil {
		return nil, err
	}
	budget := model.ImageRequestBudget{ChatTokenBudget: chatTokenBudget, MaxBytes: int(params.ImageRequestMaxBytes), UnknownModelTokensPerImage: fallback, Logger: logger}
	if params.ReasoningEffort == "default" {
		params.ReasoningEffort = ""
	}
	if p.oauth != nil {
		backend, err := codex.NewModel(p.oauth, name, prompt, params.ReasoningEffort)
		if err != nil {
			return nil, err
		}
		return backend.WithTools(registry).WithImageRequestBudget(budget), nil
	}
	if p.responsesProxy != nil {
		backend, err := p.responsesProxy.NewModel(name, prompt, params.ReasoningEffort)
		if err != nil {
			return nil, err
		}
		return backend.WithTools(registry).WithImageRequestBudget(budget), nil
	}
	if (p.copilot != nil || p.gemini != nil) && params.ReasoningEffort != "" && logger != nil {
		logger.Warn("Backend has no reasoning effort parameter", zap.String("backend", p.connection.Backend))
	}
	if p.copilot != nil {
		return p.copilot.NewModel(name, prompt).WithTools(registry).WithImageRequestBudget(budget), nil
	}
	if p.gemini != nil {
		backend, err := p.gemini.NewModel(name, prompt)
		if err != nil {
			return nil, err
		}
		return backend.WithTools(registry).WithImageRequestBudget(budget), nil
	}
	key := strings.TrimSpace(p.connection.APIKey)
	var backend *model.OpenAI
	if p.connection.Backend == "ark-agent-plan" {
		backend, err = model.NewArkPlanInference(name, key, prompt, nil)
	} else {
		backend, err = model.NewOpenAI(strings.TrimSpace(p.connection.BaseURL), name, key, prompt, nil)
	}
	if err != nil {
		return nil, err
	}
	return backend.WithReasoningEffort(params.ReasoningEffort).WithTools(registry).WithImageRequestBudget(budget), nil
}
