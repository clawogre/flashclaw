package servicelog

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestChatTokenUsage(t *testing.T) {
	for _, tc := range []struct {
		name, backend, operation string
		messages                 bool
		frames                   []string
		err                      error
		level                    zapcore.Level
		want                     map[string]any
		absent                   []string
	}{
		{name: "Responses warning above 20k despite input below threshold", backend: "codex-oauth",
			frames: []string{`{"input_tokens":19000,"input_tokens_details":{"cached_tokens":8000},"output_tokens":1001,"total_tokens":20001,"output_tokens_details":{"reasoning_tokens":23,"untrusted":"private"}}`},
			level:  zap.WarnLevel, want: map[string]any{"input_tokens": int64(19000), "output_tokens": int64(1001), "total_tokens": int64(20001), "cache_hit_tokens": int64(8000), "cache_miss_tokens": int64(11000), "cache_hit_rate_pct": 8000.0 / 19000 * 100, "reasoning_tokens": int64(23), "cache_usage": "known", "provider_token_counts": map[string]int64{"input_tokens": 19000, "output_tokens": 1001, "total_tokens": 20001, "input_tokens_details.cached_tokens": 8000, "output_tokens_details.reasoning_tokens": 23}}},
		{name: "equal total threshold is info and zero hit is real", backend: "openai-compatible",
			frames: []string{`{"prompt_tokens":19999,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":0}}`},
			want:   map[string]any{"total_tokens": int64(20000), "cache_hit_rate_pct": 0.0, "cache_hit_tokens": int64(0), "cache_miss_tokens": int64(19999)}},
		{name: "equal percentage threshold is info", backend: "openai-compatible",
			frames: []string{`{"prompt_tokens":22000,"completion_tokens":2,"prompt_cache_hit_tokens":11000,"prompt_cache_miss_tokens":11000}`},
			want:   map[string]any{"cache_usage": "known", "cache_hit_rate_pct": 50.0}},
		{name: "matching cache aliases do not duplicate hits", backend: "openai-compatible",
			frames: []string{`{"prompt_tokens":30000,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":27000},"prompt_cache_hit_tokens":27000}`},
			want:   map[string]any{"cache_usage": "known", "cache_hit_tokens": int64(27000), "cache_hit_rate_pct": 90.0}},
		{name: "conflicting cache aliases are preserved but not used", backend: "openai-compatible",
			frames: []string{`{"prompt_tokens":30000,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":0},"prompt_cache_hit_tokens":27000}`},
			want:   map[string]any{"cache_usage": "inconsistent", "provider_token_counts": map[string]int64{"prompt_tokens": 30000, "completion_tokens": 1, "prompt_tokens_details.cached_tokens": 0, "prompt_cache_hit_tokens": 27000}},
			absent: []string{"cache_hit_tokens", "cache_miss_tokens", "cache_hit_rate_pct"}},
		{name: "one nonstandard cache alias is sufficient", backend: "openai-compatible",
			frames: []string{`{"prompt_tokens":30000,"completion_tokens":1,"prompt_cache_hit_tokens":27000}`},
			want:   map[string]any{"cache_usage": "known", "cache_hit_rate_pct": 90.0}},
		{name: "inflated total does not alert", backend: "openai-compatible",
			frames: []string{`{"prompt_tokens":100,"completion_tokens":1,"total_tokens":30000,"prompt_tokens_details":{"cached_tokens":0}}`},
			want:   map[string]any{"cache_hit_rate_pct": 0.0, "total_tokens_status": "inconsistent", "provider_token_counts": map[string]int64{"prompt_tokens": 100, "completion_tokens": 1, "total_tokens": 30000, "prompt_tokens_details.cached_tokens": 0}}, absent: []string{"total_tokens"}},
		{name: "underreported total is flagged explicitly", backend: "codex-oauth",
			frames: []string{`{"input_tokens":30000,"output_tokens":1,"total_tokens":100,"input_tokens_details":{"cached_tokens":0}}`},
			want:   map[string]any{"cache_hit_rate_pct": 0.0, "total_tokens_status": "inconsistent"}, absent: []string{"total_tokens"}},
		{name: "overflow invalidates even an explicit total", backend: "codex-oauth",
			frames: []string{`{"input_tokens":9223372036854775807,"output_tokens":1,"total_tokens":9223372036854775807,"input_tokens_details":{"cached_tokens":0}}`},
			want:   map[string]any{"total_tokens_status": "inconsistent"}, absent: []string{"total_tokens"}},
		{name: "Gemini merges usage frames without double counting", backend: "google-gemini",
			frames: []string{`{"promptTokenCount":24000,"cachedContentTokenCount":6000,"cacheTokensDetails":[{"modality":"TEXT","tokenCount":6000},{"modality":"IGNORE-ME","tokenCount":42}]}`, `{"cachedContentTokenCount":null,"candidatesTokenCount":100,"thoughtsTokenCount":200,"toolUsePromptTokenCount":2,"totalTokenCount":24302}`},
			level:  zap.WarnLevel, want: map[string]any{"cache_hit_rate_pct": 25.0, "cache_miss_tokens": int64(18000), "total_tokens": int64(24302), "reasoning_tokens": int64(200), "tool_use_prompt_tokens": int64(2), "provider_token_counts": map[string]int64{"promptTokenCount": 24000, "cachedContentTokenCount": 6000, "cacheTokensDetails.TEXT": 6000, "candidatesTokenCount": 100, "thoughtsTokenCount": 200, "toolUsePromptTokenCount": 2, "totalTokenCount": 24302}}},
		{name: "Gemini without authoritative total", backend: "google-gemini",
			frames: []string{`{"promptTokenCount":25000,"cachedContentTokenCount":0,"candidatesTokenCount":32}`},
			want:   map[string]any{"cache_usage": "known", "cache_hit_rate_pct": 0.0}, absent: []string{"total_tokens"}},
		{name: "Messages includes cache writes in misses", backend: "github-copilot", messages: true,
			frames: []string{`{"input_tokens":12000,"cache_creation_input_tokens":6000,"cache_read_input_tokens":6000,"output_tokens":1}`, `{"output_tokens":2000}`},
			level:  zap.WarnLevel, want: map[string]any{"input_tokens": int64(24000), "total_tokens": int64(26000), "cache_miss_tokens": int64(18000), "cache_write_tokens": int64(6000), "cache_hit_rate_pct": 25.0}},
		{name: "missing cache is not zero", backend: "ark-agent-plan",
			frames: []string{`{"prompt_tokens":32000,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":null}}`},
			want:   map[string]any{"cache_usage": "unknown", "input_tokens": int64(32000)}, absent: []string{"cache_hit_tokens", "cache_miss_tokens", "cache_hit_rate_pct"}},
		{name: "inconsistent cache is not used for alerts", backend: "openai-compatible",
			frames: []string{`{"prompt_tokens":32000,"completion_tokens":1,"prompt_cache_hit_tokens":33000,"prompt_cache_miss_tokens":0}`},
			want:   map[string]any{"cache_usage": "inconsistent"}, absent: []string{"cache_hit_rate_pct"}},
		{name: "successful request without usage still logs once", backend: "x-proxy", want: map[string]any{"cache_usage": "unknown"}, absent: []string{"input_tokens", "provider_token_counts"}},
		{name: "no log for failed attempt", backend: "x-proxy", frames: []string{`{"input_tokens":25000,"input_tokens_details":{"cached_tokens":1},"total_tokens":25010}`}, err: errors.New("fixture failed")},
		{name: "no log for compaction", operation: "model.compaction"},
		{name: "no log for memory extraction", operation: "model.memory.day"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			operation := tc.operation
			if operation == "" {
				operation = "model.complete"
			}
			// Observe Info and Warn even when Debug is off and no tracer exists.
			core, logs := observer.New(zap.InfoLevel)
			ctx := WithRequest(WithTurn(WithLogger(t.Context(), zap.New(core)), "fixture-turn"))
			attempt := StartInference(ctx, tc.backend, operation, "fixture-model", 123, 0)
			if tc.messages {
				attempt.UseMessagesUsage()
			}
			for _, raw := range tc.frames {
				attempt.Usage([]byte(raw))
			}
			attempt.Finish("", "", tc.err)
			entries := logs.All()
			if tc.want == nil {
				assert.Empty(t, entries)
				return
			}
			require.Len(t, entries, 1)
			entry := entries[0]
			assert.Equal(t, "model token usage", entry.Message)
			assert.Equal(t, tc.level, entry.Level)
			fields := entry.ContextMap()
			assert.Equal(t, "fixture-turn", fields["turn_id"])
			assert.NotEmpty(t, fields["request_id"])
			assert.Equal(t, tc.backend, fields["backend"])
			assert.Equal(t, "fixture-model", fields["model"])
			for key, expected := range tc.want {
				if pct, ok := expected.(float64); ok {
					assert.InDelta(t, pct, fields[key], 0.001, key)
				} else {
					assert.Equal(t, expected, fields[key], key)
				}
			}
			for _, key := range tc.absent {
				assert.NotContains(t, fields, key)
			}
		})
	}
}
