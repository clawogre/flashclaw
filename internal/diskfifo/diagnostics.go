package diskfifo

import (
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"git.wolfogre.com/clawogre/flashclaw/internal/diskqueue"
)

// DiagnosticLogger logs diskqueue callbacks for a fixed queue identifier.
func DiagnosticLogger(logger *zap.Logger, queue string) diskqueue.AppLogFunc {
	return func(level diskqueue.LogLevel, template string, _ ...any) {
		if level < diskqueue.WARN {
			return
		}
		severity := zapcore.WarnLevel
		if level >= diskqueue.ERROR {
			severity = zapcore.ErrorLevel
		}
		logger.Log(severity, "Disk queue diagnostic",
			zap.String("queue", queue),
			zap.String("event", diagnosticEvent(template)),
		)
	}
}

// Match the unformatted WARN and ERROR templates emitted by diskqueue.
func diagnosticEvent(template string) string {
	switch template {
	case "DISKQUEUE(%s) reading at %d of %s - %s":
		return "read_failed"
	case "DISKQUEUE(%s) jump to next file and saving bad file as %s":
		return "segment_quarantine_attempt"
	case "DISKQUEUE(%s) failed to rename bad diskqueue file %s to %s":
		return "segment_quarantine_failed"
	case "DISKQUEUE(%s) failed to sync - %s":
		return "sync_failed"
	case "DISKQUEUE(%s) failed to retrieveMetaData - %s":
		return "metadata_read_failed"
	case "DISKQUEUE(%s) failed to remove metadata file - %s":
		return "metadata_remove_failed"
	case "DISKQUEUE(%s) failed to remove data file - %s",
		"DISKQUEUE(%s) failed to Remove(%s) - %s":
		return "segment_remove_failed"
	case "DISKQUEUE(%s) %s metadata writePos %d < file size of %d, skipping to new file":
		return "stale_write_position"
	case "DISKQUEUE(%s) negative depth at tail (%d), metadata corruption, resetting 0...",
		"DISKQUEUE(%s) positive depth at tail (%d), data loss, resetting 0...":
		return "tail_depth_reset"
	case "DISKQUEUE(%s) readFileNum > writeFileNum (%d > %d), corruption, skipping to next writeFileNum and resetting 0...",
		"DISKQUEUE(%s) readPos > writePos (%d > %d), corruption, skipping to next writeFileNum and resetting 0...":
		return "read_position_reset"
	default:
		return "unknown"
	}
}
