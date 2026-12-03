// Package texttokens counts ordinary text locally for supported OpenAI models.
package texttokens

import (
	"net/url"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/tiktoken-go/tokenizer"
)

// MaxBytes bounds local counting and covers the memory request byte limit.
// Larger strings use the caller's character estimate.
const MaxBytes = 1 << 20

const (
	chunkBytes    = 32 << 10
	newlineWindow = 4 << 10
)

// Counter reports whether a local count is available. Callers keep their own
// estimates for text that cannot be counted.
type Counter func(text string) (tokens int64, ok bool)

// Provider is an optional capability of a model consuming the text.
type Provider interface {
	TextCounter() Counter
}

// FromModel returns the optional counter of a concrete model or wrapper.
func FromModel(model any) Counter {
	if provider, ok := model.(Provider); ok {
		return provider.TextCounter()
	}
	return nil
}

var (
	o200k  = sync.OnceValues(func() (tokenizer.Codec, error) { return tokenizer.Get(tokenizer.O200kBase) })
	cl100k = sync.OnceValues(func() (tokenizer.Codec, error) { return tokenizer.Get(tokenizer.Cl100kBase) })
)

// ForOpenAI returns a counter for the public OpenAI /v1 base and explicitly
// supported model IDs.
func ForOpenAI(base *url.URL, model string) Counter {
	if base == nil || base.Scheme != "https" || base.Opaque != "" || base.User != nil || base.RawQuery != "" ||
		base.ForceQuery || base.Fragment != "" || base.RawPath != "" ||
		(base.Path != "/v1" && base.Path != "/v1/") {
		return nil
	}
	// Fold ASCII host casing only. Unicode case folding can turn a different
	// hostname into the allowlisted spelling.
	for _, r := range base.Host {
		if r > 127 {
			return nil
		}
	}
	switch strings.ToLower(base.Host) {
	case "api.openai.com", "api.openai.com:443":
	default:
		return nil
	}

	switch model {
	case "gpt-5", "gpt-5-2025-08-07", "gpt-4.1", "gpt-4.1-2025-04-14", "gpt-4o", "gpt-4o-2024-05-13":
		return counter(o200k)
	case "gpt-4", "gpt-4-0314", "gpt-3.5-turbo", "gpt-3.5-turbo-0125":
		return counter(cl100k)
	default:
		return nil
	}
}

func counter(load func() (tokenizer.Codec, error)) Counter {
	return func(text string) (int64, bool) {
		if len(text) > MaxBytes || !utf8.ValidString(text) {
			return 0, false
		}
		codec, err := load()
		if err != nil {
			return 0, false
		}
		// Count treats special-token spellings as ordinary input.
		var total int64
		for len(text) > chunkBytes {
			end := chunkEnd(text)
			n, err := codec.Count(text[:end])
			if err != nil {
				return 0, false
			}
			total += int64(n)
			text = text[end:]
		}
		n, err := codec.Count(text)
		if err != nil {
			return 0, false
		}
		return total + int64(n), true
	}
}

// Start a new encoding at a nearby line boundary if possible. Counting
// chunks independently approximates merges and pre-tokenization at the split.
func chunkEnd(text string) int {
	start := chunkBytes - newlineWindow
	if i := strings.LastIndexByte(text[start:chunkBytes], '\n'); i >= 0 {
		return start + i + 1
	}
	end := chunkBytes
	for !utf8.RuneStart(text[end]) {
		end--
	}
	return end
}
