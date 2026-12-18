package servicelog

import (
	"encoding/json"
	"math"
	"time"

	"go.uber.org/zap"
)

const cacheWarningTokenThreshold = 20_000

// tokenUsage holds the latest cumulative counters and retains fields from
// earlier frames when a provider splits input and output usage across events.
// Only documented numeric counters are retained, never arbitrary wire values.
type tokenUsage struct {
	counts   map[string]int64
	messages bool
	gemini   bool
}

var usageCounters = []string{
	"input_tokens", "output_tokens", "prompt_tokens", "completion_tokens", "total_tokens",
	"prompt_cache_hit_tokens", "prompt_cache_miss_tokens",
	"cache_read_input_tokens", "cache_creation_input_tokens",
	"promptTokenCount", "candidatesTokenCount", "cachedContentTokenCount", "thoughtsTokenCount", "toolUsePromptTokenCount", "totalTokenCount",
}

var usageDetailCounters = []string{
	"cached_tokens", "reasoning_tokens", "audio_tokens", "audio_cached_tokens", "image_tokens", "video_tokens", "text_tokens",
	"accepted_prediction_tokens", "rejected_prediction_tokens",
}

// UseMessagesUsage selects Messages semantics: input_tokens does not include
// cache reads or writes, unlike the input count in Responses.
func (a *InferenceAttempt) UseMessagesUsage() {
	if a != nil && a.chatUsage != nil {
		a.chatUsage.messages = true
	}
}

func (u *tokenUsage) record(name string, raw json.RawMessage) {
	var n *int64
	if json.Unmarshal(raw, &n) == nil && n != nil && *n >= 0 {
		if u.counts == nil {
			u.counts = make(map[string]int64)
		}
		u.counts[name] = *n
	}
}

func (u *tokenUsage) observe(data map[string]json.RawMessage) {
	for _, key := range usageCounters {
		if raw, ok := data[key]; ok {
			u.record(key, raw)
		}
	}
	for _, key := range []string{"input_tokens_details", "output_tokens_details", "prompt_tokens_details", "completion_tokens_details", "cache_creation"} {
		var details map[string]json.RawMessage
		if raw, ok := data[key]; !ok || json.Unmarshal(raw, &details) != nil {
			continue
		}
		keys := usageDetailCounters
		if key == "cache_creation" {
			keys = []string{"ephemeral_5m_input_tokens", "ephemeral_1h_input_tokens"}
		}
		for _, name := range keys {
			if raw, ok := details[name]; ok {
				u.record(key+"."+name, raw)
			}
		}
	}
	for _, key := range []string{"promptTokensDetails", "cacheTokensDetails", "candidatesTokensDetails", "toolUsePromptTokensDetails"} {
		var details []struct {
			Modality string          `json:"modality"`
			Count    json.RawMessage `json:"tokenCount"`
		}
		if raw, ok := data[key]; !ok || json.Unmarshal(raw, &details) != nil {
			continue
		}
		for _, detail := range details {
			switch detail.Modality {
			case "TEXT", "IMAGE", "VIDEO", "AUDIO", "DOCUMENT", "MODALITY_UNSPECIFIED":
				u.record(key+"."+detail.Modality, detail.Count)
			}
		}
	}
}

type count struct {
	value int64
	known bool
}

func (u *tokenUsage) first(names ...string) count {
	for _, name := range names {
		if n, ok := u.counts[name]; ok {
			return count{n, true}
		}
	}
	return count{}
}

func sumCounts(counts ...count) count {
	result := count{known: true}
	for _, n := range counts {
		if !n.known || n.value > math.MaxInt64-result.value {
			return count{}
		}
		result.value += n.value
	}
	return result
}

func (u *tokenUsage) log(logger *zap.Logger, at time.Time) {
	input := u.first("input_tokens", "prompt_tokens", "promptTokenCount")
	output := u.first("output_tokens", "completion_tokens", "candidatesTokenCount")
	total := u.first("total_tokens", "totalTokenCount")
	cacheWrite := u.first("cache_creation_input_tokens")
	hit := u.first("input_tokens_details.cached_tokens", "prompt_tokens_details.cached_tokens", "prompt_cache_hit_tokens", "cachedContentTokenCount")
	miss := u.first("prompt_cache_miss_tokens")
	if u.messages {
		hit = u.first("cache_read_input_tokens")
		miss = sumCounts(input, cacheWrite)
		input = sumCounts(miss, hit)
	} else if !input.known {
		input = sumCounts(hit, miss)
	}
	if !total.known && !u.gemini {
		// Gemini's total can include thoughts and tool-use tokens not in its
		// prompt and candidate counters. Only use its explicit total.
		total = sumCounts(input, output)
	}
	cacheState := "unknown"
	if input.known && (hit.known && hit.value > input.value || miss.known && miss.value > input.value ||
		hit.known && miss.known && hit.value != input.value-miss.value) {
		cacheState = "inconsistent"
		hit, miss = count{}, count{}
	} else if input.known {
		switch {
		case hit.known:
			miss = count{input.value - hit.value, true}
		case miss.known:
			hit = count{input.value - miss.value, true}
		}
	}
	fields := []zap.Field{zap.Time("event_at", at)}
	if len(u.counts) != 0 {
		fields = append(fields, zap.Any("provider_token_counts", u.counts))
	}
	for _, token := range []struct {
		name string
		count
	}{
		{"input_tokens", input}, {"output_tokens", output}, {"total_tokens", total},
		{"cache_hit_tokens", hit}, {"cache_miss_tokens", miss}, {"cache_write_tokens", cacheWrite},
		{"reasoning_tokens", u.first("output_tokens_details.reasoning_tokens", "completion_tokens_details.reasoning_tokens", "thoughtsTokenCount")},
		{"tool_use_prompt_tokens", u.first("toolUsePromptTokenCount")},
	} {
		if token.known {
			fields = append(fields, zap.Int64(token.name, token.value))
		}
	}
	level := zap.InfoLevel
	if input.known && input.value > 0 && hit.known {
		cacheState = "known"
		fields = append(fields, zap.Float64("cache_hit_rate_pct", float64(hit.value)/float64(input.value)*100))
		if total.known && total.value > cacheWarningTokenThreshold && hit.value < miss.value {
			level = zap.WarnLevel
		}
	}
	fields = append(fields, zap.String("cache_usage", cacheState))
	logger.Log(level, "model token usage", fields...)
}
