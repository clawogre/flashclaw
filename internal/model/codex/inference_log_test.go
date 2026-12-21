package codex

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
)

type waitingInferenceFixture struct {
	parts []string
	pause time.Duration
}

func (r *waitingInferenceFixture) Read(buf []byte) (int, error) {
	for len(r.parts) != 0 && r.parts[0] == "" {
		r.parts = r.parts[1:]
		time.Sleep(r.pause)
	}
	if len(r.parts) == 0 {
		return 0, io.EOF
	}
	n := copy(buf, r.parts[0])
	r.parts[0] = r.parts[0][n:]
	if r.parts[0] == "" {
		r.parts = r.parts[1:]
	}
	return n, nil
}

func TestInferenceLogSeparatesInterruptedAndCompletedStreams(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const delta = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"synthetic-marker\"}\n\n"
		const final = "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n"
		dir := filepath.Join(t.TempDir(), "log")
		daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
		require.NoError(t, err)
		defer func() { assert.NoError(t, daily.Close()) }()
		ctx := servicelog.WithRequest(servicelog.WithTurn(servicelog.WithLogger(t.Context(), daily.Logger()), "fixture-turn"))
		read := func(body io.Reader) error {
			attempt := servicelog.StartInference(ctx, "x-proxy", "model.complete", "fixture-model", 123, 0)
			attempt.HTTP(200)
			_, err := readCompletion(body, responseOptions{backend: xProxyBackend, attempt: attempt})
			phase := ""
			if err != nil {
				phase = "stream"
			}
			attempt.Finish(phase, "", err)
			return err
		}

		require.Error(t, read(strings.NewReader(strings.Repeat(delta, 3))))
		// Number 200 is the terminal event. A single read can contain many
		// events; the pause marks an actual gap between two complete SSE frames.
		const pause = 1200 * time.Millisecond
		require.NoError(t, read(&waitingInferenceFixture{parts: []string{
			strings.Repeat(delta, 100), "", strings.Repeat(delta, 99) + final,
		}, pause: pause}))
		raw, err := os.ReadFile(filepath.Join(dir, time.Now().Format("060102")+".log"))
		require.NoError(t, err)
		require.NotContains(t, string(raw), "synthetic-marker")
		type row struct {
			Message  string    `json:"msg"`
			TurnID   string    `json:"turn_id"`
			Series   string    `json:"request_id"`
			Attempt  int       `json:"attempt"`
			Sequence int       `json:"sequence"`
			Kind     string    `json:"frame_type"`
			Arrived  time.Time `json:"arrived_at"`
			Status   int       `json:"http_status"`
			Outcome  string    `json:"outcome"`
		}
		var sequences [2][]row
		var finishes, statuses [2]string
		var series string
		for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
			var entry row
			require.NoError(t, json.Unmarshal([]byte(line), &entry))
			if entry.TurnID == "" {
				continue
			}
			require.Equal(t, "fixture-turn", entry.TurnID)
			require.NotEmpty(t, entry.Series)
			if series == "" {
				series = entry.Series
			}
			require.Equal(t, series, entry.Series)
			require.Contains(t, []int{1, 2}, entry.Attempt)
			i := entry.Attempt - 1
			switch entry.Message {
			case "model HTTP response":
				assert.Equal(t, 200, entry.Status)
				statuses[i] = entry.Message
			case "model stream frame":
				require.Equal(t, len(sequences[i])+1, entry.Sequence)
				sequences[i] = append(sequences[i], entry)
			case "model request finished":
				finishes[i] = entry.Outcome
			}
		}
		require.Len(t, sequences[0], 3)
		require.Len(t, sequences[1], 200)
		assert.Equal(t, pause, sequences[1][100].Arrived.Sub(sequences[1][99].Arrived))
		assert.Equal(t, "response.output_text.delta", sequences[1][99].Kind)
		assert.Equal(t, "response.completed", sequences[1][199].Kind)
		assert.Equal(t, [2]string{"failed", "success"}, finishes)
		assert.Equal(t, [2]string{"model HTTP response", "model HTTP response"}, statuses)
	})
}
