package texttokens

import (
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tiktoken-go/tokenizer"
)

func TestForOpenAI(t *testing.T) {
	for _, tc := range []struct {
		name string
		want int64
	}{
		{"gpt-5", 8}, {"gpt-5-2025-08-07", 8}, {"gpt-4.1", 8}, {"gpt-4.1-2025-04-14", 8},
		{"gpt-4o", 8}, {"gpt-4o-2024-05-13", 8},
		{"gpt-4", 9}, {"gpt-4-0314", 9}, {"gpt-3.5-turbo", 9}, {"gpt-3.5-turbo-0125", 9},
		{"gpt-6", 0}, {"gpt-6-sol", 0}, {"gpt-4o-2099-01-01", 0}, {"gpt-5-private", 0},
		{"ft:gpt-4o", 0}, {"GPT-4o", 0}, {"gpt-35-turbo", 0}, {" gpt-4o", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, _ := url.Parse("https://api.openai.com/v1")
			count := ForOpenAI(base, tc.name)
			if (count == nil) != (tc.want == 0) {
				t.Fatalf("availability = %t, want %t", count != nil, tc.want != 0)
			}
			if count != nil {
				if got, ok := count("お誕生日おめでとう"); !ok || got != tc.want {
					t.Fatalf("count = %d, %t, want %d, true", got, ok, tc.want)
				}
			}
		})
	}
}

func TestForOpenAIOrigin(t *testing.T) {
	for _, tc := range []struct {
		base string
		want bool
	}{
		{"https://api.openai.com/v1", true}, {"https://API.OPENAI.COM:443/v1/", true},
		{"https://compatible.example/v1", false}, {"https://api.openai.com.example/v1", false},
		{"https://api.openaİ.com/v1", false}, {"https://api.openai.com:8443/v1", false}, {"https://api.openai.com/proxy/v1", false},
		{"https://api.openai.com", false}, {"https://api.openai.com/%761", false},
		{"https://api.openai.com/v1?q=1", false}, {"https://api.openai.com/v1#fragment", false},
		{"http://api.openai.com/v1", false}, {"https://user@api.openai.com/v1", false},
	} {
		t.Run(tc.base, func(t *testing.T) {
			base, err := url.Parse(tc.base)
			require.NoError(t, err)
			if got := ForOpenAI(base, "gpt-4o") != nil; got != tc.want {
				t.Fatalf("availability = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestCountFallback(t *testing.T) {
	count := counter(o200k)
	for _, input := range []string{"\xff", strings.Repeat("a", MaxBytes+1)} {
		if got, ok := count(input); ok || got != 0 {
			t.Fatalf("count = %d, %t, want 0, false", got, ok)
		}
	}
	for _, load := range []func() (tokenizer.Codec, error){
		func() (tokenizer.Codec, error) { return nil, errors.New("unavailable") },
		func() (tokenizer.Codec, error) { return failingCodec{}, nil },
	} {
		if got, ok := counter(load)("hello"); ok || got != 0 {
			t.Fatalf("count = %d, %t, want 0, false", got, ok)
		}
	}
}

type failingCodec struct {
	tokenizer.Codec
}

func (failingCodec) Count(string) (int, error) { return 1, errors.New("count failed") }

func TestCountConcurrentOrdinaryText(t *testing.T) {
	for _, count := range []Counter{counter(o200k), counter(cl100k)} {
		for range 8 {
			t.Run("shared codec", func(t *testing.T) {
				t.Parallel()
				for range 20 {
					for input, want := range map[string]int64{"": 0, "hello world": 2} {
						if got, ok := count(input); !ok || got != want {
							t.Fatalf("count(%q) = %d, %t, want %d, true", input, got, ok, want)
						}
					}
					if got, ok := count("<|endoftext|>"); !ok || got <= 1 {
						t.Fatalf("ordinary special-token literal count = %d, %t", got, ok)
					}
				}
			})
		}
	}
}

func TestCountAcrossChunkBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		split int
	}{
		{"newline preferred", strings.Repeat("a", chunkBytes-12) + "\n你好 world and more", chunkBytes - 11},
		{"UTF-8 boundary", strings.Repeat("a", chunkBytes-1) + "🌍 world", chunkBytes - 1},
		{"no nearby newline", "\n" + strings.Repeat("a", chunkBytes+1), chunkBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := chunkEnd(tc.input); got != tc.split {
				t.Fatalf("chunk end = %d, want %d", got, tc.split)
			}
			count := counter(o200k)
			first, firstOK := count(tc.input[:tc.split])
			second, secondOK := count(tc.input[tc.split:])
			if got, ok := count(tc.input); !ok || !firstOK || !secondOK || got != first+second {
				t.Fatalf("count = %d, %t; chunk counts = %d, %d", got, ok, first, second)
			}
		})
	}
}

func TestCountOfficialOrdinaryParity(t *testing.T) {
	// Python tiktoken 0.14.0 encode_ordinary, using official vocabularies.
	for _, tc := range []struct {
		name, text    string
		o200k, cl100k int64
	}{
		{"plain", "Please summarize the decisions made in the conversation.", 9, 9},
		{"mixed", "总结 decisions 和下一步 actions。", 7, 9},
		{"emoji", "✅ 🚀 👩‍💻 🌍", 10, 14},
		{"code", "func add(a, b int) int { return a + b }\n", 14, 14},
		{"digits", "123456789012345678901234567890", 10, 10},
		{"JSON", `{"name":"read","arguments":"{\"path\":\"文件.go\"}"}`, 15, 15},
		{"special-token literal", "<|endoftext|>", 7, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, encoding := range []struct {
				name  string
				count Counter
				want  int64
			}{
				{"o200k_base", counter(o200k), tc.o200k},
				{"cl100k_base", counter(cl100k), tc.cl100k},
			} {
				if got, ok := encoding.count(tc.text); !ok || got != encoding.want {
					t.Errorf("%s: count = %d, %t; want %d, true", encoding.name, got, ok, encoding.want)
				}
			}
		})
	}
}
