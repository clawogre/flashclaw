package diskfifo

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"git.wolfogre.com/clawogre/flashclaw/internal/diskqueue"
)

func TestDiagnosticLogger(t *testing.T) {
	tests := []struct {
		name, queue, template string
		level                 diskqueue.LogLevel
		wantLevel, wantEvent  string
	}{
		{"info ignored", "memory-epochs", "DISKQUEUE(%s): closing", diskqueue.INFO, "", ""},
		{"read failure", "langfuse-observations", "DISKQUEUE(%s) reading at %d of %s - %s", diskqueue.ERROR, "error", "read_failed"},
		{"quarantine attempt", "langfuse-observations", "DISKQUEUE(%s) jump to next file and saving bad file as %s", diskqueue.WARN, "warn", "segment_quarantine_attempt"},
		{"quarantine failure", "memory-epochs", "DISKQUEUE(%s) failed to rename bad diskqueue file %s to %s", diskqueue.ERROR, "error", "segment_quarantine_failed"},
		{"metadata read failure", "memory-epochs", "DISKQUEUE(%s) failed to retrieveMetaData - %s", diskqueue.ERROR, "error", "metadata_read_failed"},
		{"fatal sync failure", "memory-epochs", "DISKQUEUE(%s) failed to sync - %s", diskqueue.FATAL, "error", "sync_failed"},
		{"higher unknown severity", "memory-epochs", "DISKQUEUE(%s) failed to sync - %s", diskqueue.FATAL + 1, "error", "sync_failed"},
		{"unknown template", "memory-epochs", "DISKQUEUE(%s) failed to sync - %s /synthetic/private-template", diskqueue.WARN, "warn", "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			encoder := zapcore.NewJSONEncoder(zapcore.EncoderConfig{
				LevelKey:    "level",
				MessageKey:  "msg",
				EncodeLevel: zapcore.LowercaseLevelEncoder,
			})
			logger := zap.New(zapcore.NewCore(encoder, zapcore.AddSync(&output), zap.DebugLevel))
			callback := DiagnosticLogger(logger, tt.queue)
			callback(tt.level, tt.template, "synthetic-runtime-queue", 123456,
				"/synthetic/private-segment", errors.New("synthetic-credential"),
				[]byte("synthetic-queue-data"))

			if tt.wantLevel == "" {
				require.Empty(t, output.String())
				return
			}

			// Decode the object field by field so duplicate keys cannot be discarded.
			decoder := json.NewDecoder(&output)
			token, err := decoder.Token()
			require.NoError(t, err)
			require.Equal(t, json.Delim('{'), token)
			fields := make(map[string]string)
			for decoder.More() {
				token, err := decoder.Token()
				require.NoError(t, err)
				key, ok := token.(string)
				require.True(t, ok)
				require.NotContains(t, fields, key)

				var value string
				require.NoError(t, decoder.Decode(&value))
				fields[key] = value
			}
			token, err = decoder.Token()
			require.NoError(t, err)
			require.Equal(t, json.Delim('}'), token)
			_, err = decoder.Token()
			require.ErrorIs(t, err, io.EOF)
			require.Equal(t, map[string]string{
				"level": tt.wantLevel,
				"msg":   "Disk queue diagnostic",
				"queue": tt.queue,
				"event": tt.wantEvent,
			}, fields)
		})
	}
}
