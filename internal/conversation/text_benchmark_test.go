package conversation

import (
	"net/url"
	"strings"
	"testing"

	"git.wolfogre.com/clawogre/flashclaw/internal/texttokens"
)

func BenchmarkHistoryTextCount(b *testing.B) {
	base, _ := url.Parse("https://api.openai.com/v1")
	count := texttokens.ForOpenAI(base, "gpt-4o")
	for _, sample := range []struct{ name, text string }{
		{"plain", "Please summarize the decisions made in the conversation."},
		{"code", "func add(a, b int) int { return a + b }\n"},
		{"mixed", "总结 decisions 和下一步 actions。"},
		{"emoji", "✅ 🚀 👩‍💻 🌍"},
		{"digits", "123456789012345678901234567890"},
		{"toolJSON", `{"name":"read","arguments":"{\"path\":\"文件.go\"}"}`},
		{"longPiece", "a"},
	} {
		text := strings.Repeat(sample.text, (16<<10)/len(sample.text))
		b.Run(sample.name+"/character", func(b *testing.B) {
			b.SetBytes(int64(len(text)))
			b.ReportAllocs()
			for b.Loop() {
				estimateMessage(text)
			}
		})
		b.Run(sample.name+"/local", func(b *testing.B) {
			if _, ok := count(text); !ok {
				b.Fatal("count unavailable")
			}
			b.SetBytes(int64(len(text)))
			b.ReportAllocs()
			for b.Loop() {
				count(text)
			}
		})
	}
}

func BenchmarkActiveHistoryTextCounts(b *testing.B) {
	base, _ := url.Parse("https://api.openai.com/v1")
	local := historyEstimator{count: texttokens.ForOpenAI(base, "gpt-4o")}
	const userLine = "Please review the Go changes and summarize 下一步.\n"
	const assistantLine = "Implemented the check and reran tests.\nfunc add(a, b int) int { return a + b }\n"
	turn := StoredTurn{User: strings.Repeat(userLine, 60), Assistant: strings.Repeat(assistantLine, 14)}
	const turns = 64
	for _, estimator := range []struct {
		name     string
		estimate historyEstimator
	}{
		{"character", historyEstimator{count: func(string) (int64, bool) { return 0, false }}},
		{"local", local},
	} {
		b.Run(estimator.name, func(b *testing.B) {
			b.SetBytes(turns * int64(len(turn.User)+len(turn.Assistant)))
			b.ReportAllocs()
			// Warm up the immutable vocabulary before measuring history scanning.
			estimator.estimate.turn(turn)
			var total int64
			for b.Loop() {
				total = 0
				for range turns {
					total += estimator.estimate.turn(turn)
				}
			}
			b.ReportMetric(float64(total), "estimated-tokens/history")
		})
	}
}
