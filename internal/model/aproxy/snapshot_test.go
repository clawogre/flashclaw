package aproxy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/model"
)

func TestUsageSnapshots(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2031, 1, 2, 1, 0, 0, 0, time.FixedZone("fixture", 8*60*60))
	modelsPath := filepath.Join(dir, "models.2031-01-02.json")
	quotaPath := filepath.Join(dir, "usage.2031-01-02.json")
	modelsTime, quotaTime := now.Add(-time.Minute), now.Add(-2*time.Minute)
	const models = `{"ok":true,"data":[{"id":"auto","load":null,"displayFactor":null},{"id":"low","load":"low","displayFactor":"8x"},{"id":"high","name":"Fixture","load":"high","displayFactor":"2.5x"}]}`
	const quota = `{"ok":true,"data":{"windows":[{"level":"other"},{"level":"subscribe_window","quota":{"total":"40.1","used":"5.2","remaining":"34.9","unit":"USD","resetAt":"2031-02-01T00:00:00Z"}}]}}`
	write := func(path, data string, at time.Time) {
		t.Helper()
		require.NoError(t, os.WriteFile(path, []byte(data), 0600))
		require.NoError(t, os.Chtimes(path, at, at))
	}
	write(modelsPath, strings.Repeat(" ", int(snapshotTailLimit))+"\n"+models+"\n \n{\"ok\":", modelsTime)
	write(quotaPath, "{\"ok\":false}\n"+quota, quotaTime)
	require.NoError(t, os.Chmod(dir, 0770))
	require.NoError(t, os.Chmod(modelsPath, 0660))
	view, err := usageAt(t.Context(), dir, now)
	require.NoError(t, err)
	require.NotNil(t, view.AProxy)
	assert.True(t, view.AProxy.ModelsStatus.Fallback)
	assert.False(t, view.AProxy.QuotaStatus.Fallback)
	assert.True(t, view.AProxy.ModelsStatus.FileModified.Equal(modelsTime))
	assert.True(t, view.AProxy.QuotaStatus.FileModified.Equal(quotaTime))
	assert.Equal(t, []model.AProxyModelLoad{{Name: "Fixture", Load: "high", Factor: "2.5x"}, {Name: "low", Load: "low", Factor: "8x"}, {Name: "auto"}}, view.AProxy.Models)
	require.NotNil(t, view.AProxy.Monthly)
	assert.InDelta(t, 34.9, view.AProxy.Monthly.Remaining, 0.001)

	write(modelsPath, models+"\n"+strings.Repeat("x", int(snapshotTailLimit)+1), modelsTime)
	view, err = usageAt(t.Context(), dir, now)
	require.NoError(t, err)
	assert.True(t, view.AProxy.ModelsStatus.Invalid)
	assert.False(t, view.AProxy.ModelsStatus.Fallback)
	require.NotNil(t, view.AProxy.Monthly)

	require.NoError(t, os.Remove(modelsPath))
	require.NoError(t, os.Symlink(quotaPath, modelsPath))
	view, err = usageAt(t.Context(), dir, now)
	require.NoError(t, err)
	assert.True(t, view.AProxy.ModelsStatus.Invalid)
	require.NotNil(t, view.AProxy.Monthly)

	view, err = usageAt(t.Context(), dir, now.AddDate(0, 0, 1))
	require.NoError(t, err)
	assert.Zero(t, view.AProxy.ModelsStatus)
	assert.Zero(t, view.AProxy.QuotaStatus)
	assert.Nil(t, view.AProxy.Monthly)
}
