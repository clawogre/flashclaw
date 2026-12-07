package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"flashclaw/internal/conversation"
)

type recoveryWorkKey struct{}

type recoveryWork struct {
	marker recoveryMarker
	store  recoveryFiles
	ready  <-chan struct{}
}

// The SDK starts its update worker alongside the poller. The first getUpdates
// request is a readiness signal even for topics that have no incoming updates.
type recoveryPollingClient struct {
	mediaAPIClient
	ready chan struct{}
	once  sync.Once
}

func (c *recoveryPollingClient) Do(request *http.Request) (*http.Response, error) {
	if request.Context().Err() == nil && strings.HasSuffix(request.URL.Path, "/getUpdates") {
		c.once.Do(func() { close(c.ready) })
	}
	return c.mediaAPIClient.Do(request)
}

const restartProgressLine = "🟢 服务已经重启"

type recoveryStoreKey struct{}

// WithRecoveryDirectory scopes markers to the configured user and a private
// directory beside the history database.
func WithRecoveryDirectory(ctx context.Context, directory string, userID int64) context.Context {
	return context.WithValue(ctx, recoveryStoreKey{}, recoveryFiles{directory: directory, userID: userID})
}

type recoveryFiles struct {
	directory string
	userID    int64
}

func (s recoveryFiles) name(key conversation.Key) string {
	return filepath.Join(s.directory, fmt.Sprintf("%d_%d_%d.json", s.userID, key.ChatID, key.ThreadID))
}

func normalizeRecoveryProgress(progress acknowledgedProgress) acknowledgedProgress {
	if progress.MessageID <= 0 || utf16Units(progress.Text) > turnProgressMaxUTF16 {
		return acknowledgedProgress{}
	}
	return progress
}

func (s recoveryFiles) save(key conversation.Key, progress acknowledgedProgress) error {
	if err := os.Mkdir(s.directory, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	progress = normalizeRecoveryProgress(progress)
	info, err := os.Lstat(s.directory)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("recovery directory must be private")
	}
	file, err := os.CreateTemp(s.directory, ".marker-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	writeErr := json.NewEncoder(file).Encode(progress)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), s.name(key)); err != nil {
		return err
	}
	if err := s.syncDirectory(); err != nil {
		return err
	}
	return syncRecoveryDirectory(filepath.Dir(s.directory))
}

func (s recoveryFiles) syncDirectory() error {
	return syncRecoveryDirectory(s.directory)
}

func syncRecoveryDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

type recoveryMarker struct {
	key      conversation.Key
	progress acknowledgedProgress
}

// listAuthorized builds a bounded startup worklist. The worker must still
// claim its marker through the store before publishing or starting recovery.
func (s recoveryFiles) listAuthorized(allowed map[int64]bool) ([]recoveryMarker, error) {
	info, err := os.Lstat(s.directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("recovery directory must be private")
	}
	entries, err := os.ReadDir(s.directory)
	if err != nil {
		return nil, err
	}
	var markers []recoveryMarker
	for _, entry := range entries {
		var user int64
		var key conversation.Key
		n, err := fmt.Sscanf(entry.Name(), "%d_%d_%d.json", &user, &key.ChatID, &key.ThreadID)
		if err != nil || n != 3 || user != s.userID || !allowed[key.ChatID] ||
			key.ThreadID < 0 || key.ThreadID == 1 || filepath.Base(s.name(key)) != entry.Name() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			continue
		}
		file, err := os.Open(s.name(key))
		if err != nil {
			return nil, err
		}
		var progress acknowledgedProgress
		err = json.NewDecoder(io.LimitReader(file, 32<<10)).Decode(&progress)
		closeErr := file.Close()
		if err != nil || closeErr != nil {
			return nil, errors.Join(err, closeErr)
		}
		markers = append(markers, recoveryMarker{key: key, progress: normalizeRecoveryProgress(progress)})
	}
	return markers, nil
}

// claim removes the marker durably before crossing an external side-effect
// boundary. A crash after claim can lose this recovery, but cannot repeat it.
func (s recoveryFiles) claim(key conversation.Key) (bool, error) {
	if err := os.Remove(s.name(key)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, s.syncDirectory()
}

type recoveryProgressSender func(context.Context, conversation.Key, int, string) error

// resume is called once a topic worker can accept new Telegram follow-ups.
func (m recoveryMarker) resume(ctx context.Context, claim func(conversation.Key) (bool, error), send recoveryProgressSender, turn func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	claimed, err := claim(m.key)
	if err != nil || !claimed {
		return err
	}
	err = m.announce(ctx, send)
	if stop := ctx.Err(); stop != nil {
		return stop
	}
	return errors.Join(err, turn(ctx))
}

func (m recoveryMarker) announce(ctx context.Context, send recoveryProgressSender) error {
	if m.progress.MessageID != 0 && m.progress.Text != "" {
		text := m.progress.Text + "\n" + restartProgressLine
		if utf16Units(text) <= turnProgressMaxUTF16 {
			err := send(ctx, m.key, m.progress.MessageID, text)
			if !canFallbackProgressEdit(err) {
				return err
			}
		}
	}
	return send(ctx, m.key, 0, restartProgressLine)
}
