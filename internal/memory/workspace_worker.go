package memory

import (
	"context"
	"errors"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/storage/sqlite"
)

// WorkspaceScopes pages over the currently authorized conversation scopes,
// ordered by internal ID. It may return an empty page with an advanced cursor
// when some candidates were denied. Returning the input cursor ends the scan.
type WorkspaceScopes func(context.Context, int64, int) ([]sqlite.ScopedIdentity, int64, error)

type ScopedImageSummary func(context.Context, string, []string) (string, error)

type workspaceExtraction struct {
	store        *sqlite.Store
	scopes       WorkspaceScopes
	images       func(sqlite.ScopedIdentity) ScopedImageSummary
	cursor       int64
	epochCursors map[sqlite.Scope]int64
}

// ActivateWorkspaceMemory configures shared extraction and rollups before Run.
// The scope provider checks current grants for both extraction and file recovery.
func (w *Worker) ActivateWorkspaceMemory(ctx context.Context, store *sqlite.Store, zone string, now time.Time,
	scopes WorkspaceScopes, images func(sqlite.ScopedIdentity) ScopedImageSummary) error {
	if scopes == nil {
		return errors.New("workspace memory requires authorized scope discovery")
	}
	extraction := &workspaceExtraction{store: store, scopes: scopes, images: images, epochCursors: make(map[sqlite.Scope]int64)}
	if err := w.activateWorkspaceRollups(ctx, store, zone, now, func(ctx context.Context) ([]string, error) {
		return w.recoverWorkspaceDates(ctx, extraction)
	}); err != nil {
		return err
	}
	w.workspaceExtraction = extraction
	return nil
}

func (w *Worker) drainWorkspace(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	work := w.workspaceExtraction
	for visited := 0; visited < maxHourlyItems && ctx.Err() == nil; visited++ {
		scopes, cursor, err := work.scopes(ctx, work.cursor, 1)
		if err != nil || cursor < work.cursor || len(scopes) > 1 {
			w.log.Error("List authorized workspace conversations failed")
			return
		}
		if cursor == work.cursor {
			work.cursor = 0
			return
		}
		work.cursor = cursor
		if len(scopes) == 0 {
			continue
		}
		scope := scopes[0]
		after := work.epochCursors[scope.Scope]
		epochs, err := work.store.PendingEpochs(ctx, scope.Scope, after, 1)
		if err == nil && len(epochs) == 0 && after != 0 {
			delete(work.epochCursors, scope.Scope)
			epochs, err = work.store.PendingEpochs(ctx, scope.Scope, 0, 1)
		}
		if err != nil {
			w.log.Error("List pending workspace epochs failed", zap.Int64("conversation_id", scope.Scope.ID()))
			continue
		}
		if len(epochs) == 0 {
			continue
		}
		var summarizeImages ScopedImageSummary
		if work.images != nil {
			summarizeImages = work.images(scope)
		}
		epoch := epochs[0]
		if err := w.ExtractWorkspaceEpoch(ctx, work.store, scope.Scope, epoch.ID, time.Now(), summarizeImages); err != nil {
			work.epochCursors[scope.Scope] = epoch.ID
			w.log.Error("Workspace memory extraction failed", memoryFailureFields(err, zap.Int64("epoch_id", epoch.ID))...)
		}
	}
}

func (w *Worker) recoverWorkspaceDates(ctx context.Context, work *workspaceExtraction) ([]string, error) {
	files, err := w.openPeriods(false)
	if err != nil {
		return nil, err
	}
	if files != nil {
		defer files.Close()
	}
	const pageSize = 32
	var blocked []string
	for cursor := int64(0); ; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		scopes, next, err := work.scopes(ctx, cursor, pageSize)
		if err != nil {
			return nil, err
		}
		if next == cursor {
			return blocked, nil
		}
		if next < cursor {
			return nil, errors.New("invalid workspace recovery cursor")
		}
		for _, scope := range scopes {
			for after := int64(0); ; {
				epochs, err := work.store.PendingDailyEpochs(ctx, scope.Scope, after, pageSize)
				if err != nil {
					return nil, err
				}
				for _, epoch := range epochs {
					if err := RecoverWorkspaceDaily(ctx, files, work.store, scope.Scope, epoch); err != nil {
						w.log.Error("Workspace daily recovery failed", zap.Int64("epoch_id", epoch.ID))
						blocked = append(blocked, *epoch.PendingDay)
					}
					after = epoch.ID
				}
				if len(epochs) < pageSize {
					break
				}
			}
		}
		cursor = next
	}
}
