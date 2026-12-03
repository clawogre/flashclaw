package main

import (
	"context"
	"fmt"

	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/config"
	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/model/codex"
	"git.wolfogre.com/clawogre/flashclaw/internal/texttokens"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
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
}

// TextCounter explicitly forwards the primary model's optional capability.
func (m turnModels) TextCounter() texttokens.Counter {
	return texttokens.FromModel(m.Model)
}

func modelsFromConfig(cfg config.Config, prompt string, registry *tools.Registry, logger *zap.Logger) (turnModels, error) {
	primary, err := modelFromConfig(cfg.Model, cfg.Codex, prompt, registry, logger)
	if err != nil {
		return turnModels{}, err
	}
	summary := primary
	if cfg.SummaryModel != nil {
		summary, err = modelFromConfig(*cfg.SummaryModel, cfg.Codex, "", nil, logger)
		if err != nil {
			return turnModels{}, fmt.Errorf("summary_model: %w", err)
		}
	}
	if cfg.SummaryModel != nil {
		if m, ok := summary.(*codex.Model); ok {
			summary = m.WithCompactionEffort()
		}
	}
	return turnModels{Model: primary, summaryModel: summary.(summaryModel)}, nil
}
