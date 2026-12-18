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

// agree normalizes aliases only when every reported value agrees.
func (u *tokenUsage) agree(names ...string) (count, bool) {
	var result count
	for _, name := range names {
		if value, ok := u.counts[name]; ok {
			if result.known && result.value != value {
				return count{}, false
			}
			result = count{value, true}
		}
	}
	return result, true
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
	var input, output, total, hit, miss, cacheWrite count
	inputOK, outputOK := true, true
	cacheOK := true
	switch {
	case u.messages:
		output = u.first("output_tokens")
		total = u.first("total_tokens")
		cacheWrite = u.first("cache_creation_input_tokens")
		hit = u.first("cache_read_input_tokens")
		miss = sumCounts(u.first("input_tokens"), cacheWrite)
		input = sumCounts(miss, hit)
	case u.gemini:
		input = u.first("promptTokenCount")
		output = u.first("candidatesTokenCount")
		total = u.first("totalTokenCount")
		hit = u.first("cachedContentTokenCount")
	default:
		input, inputOK = u.agree("input_tokens", "prompt_tokens")
		output, outputOK = u.agree("output_tokens", "completion_tokens")
		total = u.first("total_tokens")
		hit, cacheOK = u.agree("input_tokens_details.cached_tokens", "prompt_tokens_details.cached_tokens", "prompt_cache_hit_tokens")
		miss = u.first("prompt_cache_miss_tokens")
		if inputOK && cacheOK && !input.known {
			input = sumCounts(hit, miss)
		}
	}
	// Gemini's total can include thoughts and tool-use tokens not in its
	// prompt and candidate counters; do not compare it to input + output.
	totalOK := inputOK && outputOK
	if totalOK && !u.gemini && input.known && output.known {
		sum := sumCounts(input, output)
		totalOK = sum.known && (!total.known || total.value == sum.value)
		if totalOK {
			total = sum
		}
	}
	if !totalOK {
		total = count{}
	}
	cacheState := "unknown"
	if !inputOK || !cacheOK || input.known && (hit.known && hit.value > input.value || miss.known && miss.value > input.value ||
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
	if !totalOK {
		fields = append(fields, zap.String("total_tokens_status", "inconsistent"))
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
