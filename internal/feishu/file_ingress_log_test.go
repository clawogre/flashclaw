package feishu

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
)

func TestFeishuFileIngressLogSeparatesSlotDeadlineAndInvalidMetadata(t *testing.T) {
	_, channels, _ := openTestStore(t, t.TempDir())
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, daily.Close()) })
	scope := scopeFor(fixtureConfig, incoming{chat: "oc_private"})
	bound := bindFeishuFixture(t, channels, scope)
	synctest.Test(t, func(t *testing.T) {
		ctx := servicelog.WithLogger(t.Context(), daily.Logger())
		b := bot{cfg: fixtureConfig, scoped: bound, files: &fileIngress{slots: make(chan struct{}, 1)}}
		b.files.slots <- struct{}{}
		// Quoted-source ingress skips the replay lookup but retains scope checks.
		in := incoming{id: "om_slot", fileParent: "om_parent", fileBody: new(`{"file_key":"file_v3_fixture","file_name":"private-fixture.pdf"}`)}
		_, err := b.ingestFile(ctx, in, bound.Key, scope, 0, nil)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		<-b.files.slots
		in.id = "om_metadata"
		in.fileBody = new(`{"file_name":"private-fixture.pdf"}`)
		_, err = b.ingestFile(ctx, in, bound.Key, scope, 0, nil)
		require.ErrorIs(t, err, errFileUnavailable)
	})
	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	got := make(map[string]string)
	for _, path := range paths {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.NotContains(t, string(data), "private-fixture.pdf")
		for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			var row struct {
				Msg, Stage, Outcome, Reason string
				ID                          string `json:"message_id"`
			}
			require.NoError(t, json.Unmarshal([]byte(line), &row))
			if row.Msg == "Feishu file ingress" && row.Outcome == "failed" {
				got[row.ID] = row.Stage + ":" + row.Reason
			}
		}
	}
	assert.Equal(t, map[string]string{"om_slot": "wait_slot:deadline_exceeded", "om_metadata": "validate:invalid_metadata"}, got)
}
