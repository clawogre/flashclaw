package memory

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"flashclaw/internal/storage/sqlite"
)

func workspaceDailyMarker(epoch, version int64) string {
	return fmt.Sprintf("workspace-epoch %d %d", epoch, version)
}

// RecoverWorkspaceDaily reconciles the exact prepared commit for an authorized epoch.
// A nil root means the anchored parent was checked and the memory directory is absent.
func RecoverWorkspaceDaily(ctx context.Context, files *os.Root, store *sqlite.Store, scope sqlite.Scope, epoch sqlite.Epoch) error {
	if epoch.PendingDay == nil && epoch.PendingThrough == nil {
		return nil
	}
	if epoch.PendingDay == nil || epoch.PendingThrough == nil {
		return errors.New("incomplete workspace daily checkpoint")
	}
	name := *epoch.PendingDay + ".md"
	if _, ok := dayFromName(name, time.UTC); !ok {
		return errors.New("invalid workspace daily checkpoint date")
	}
	if files == nil {
		return store.ClearDaily(ctx, scope, epoch.ID, *epoch.PendingThrough, *epoch.PendingDay)
	}
	content, file, err := openWorkspaceMarkdown(files, name)
	if err != nil {
		return err
	}
	if file != nil {
		defer file.Close()
	}
	found, err := workspaceMarker(content, workspaceDailyMarker(epoch.ID, *epoch.PendingThrough))
	if err != nil {
		return err
	}
	if !found {
		return store.ClearDaily(ctx, scope, epoch.ID, *epoch.PendingThrough, *epoch.PendingDay)
	}
	if err := syncMemoryFile(files, file); err != nil {
		return fmt.Errorf("sync recovered workspace daily marker: %w", err)
	}
	return store.ConfirmDaily(ctx, scope, epoch.ID, epoch.MemorizedThrough, *epoch.PendingThrough, *epoch.PendingDay)
}

// PublishWorkspaceDaily completes computation against expected Markdown. The caller
// serializes note publication and supplies the same snapshot given to the model.
func PublishWorkspaceDaily(ctx context.Context, files *os.Root, store *sqlite.Store, scope sqlite.Scope, epoch sqlite.Epoch, day, expected, addition string) error {
	if addition == "" {
		return store.MemorizeNoChange(ctx, scope, epoch.ID, epoch.MemorizedThrough, epoch.StableThrough)
	}
	if err := store.PrepareDaily(ctx, scope, epoch.ID, epoch.MemorizedThrough, epoch.StableThrough, day); err != nil {
		return err
	}
	marker := workspaceDailyMarker(epoch.ID, epoch.StableThrough)
	if err := publishWorkspaceBlock(files, day+".md", marker, expected, addition); err != nil {
		return err
	}
	return store.ConfirmDaily(ctx, scope, epoch.ID, epoch.MemorizedThrough, epoch.StableThrough, day)
}

func openWorkspaceMarkdown(root *os.Root, name string) ([]byte, *os.File, error) {
	file, err := openMemoryRead(root, name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("open workspace Markdown: %w", err)
	}
	data, err := readMemoryBytes(file, unlimitedMemoryRead)
	if err != nil || !utf8.Valid(data) || bytes.ContainsRune(data, 0) {
		_ = file.Close()
		return nil, nil, errors.New("workspace Markdown is unreadable or invalid")
	}
	return data, file, nil
}

func workspaceMarker(content []byte, marker string) (bool, error) {
	want := markerLine(marker)
	prefix := strings.TrimSuffix(want, " -->")
	var found bool
	lines := bytes.Split(content, []byte{'\n'})
	for i, line := range lines {
		line := bytes.TrimSuffix(line, []byte{'\r'})
		if !bytes.Contains(line, []byte(prefix)) {
			continue
		}
		if len(line) > len(prefix) && line[len(prefix)] >= '0' && line[len(prefix)] <= '9' &&
			bytes.HasPrefix(line, []byte(prefix)) {
			continue
		}
		if found || string(line) != want || i == len(lines)-1 || i == 0 || len(bytes.TrimSpace(lines[i-1])) == 0 {
			return false, errors.New("incomplete or conflicting workspace Markdown marker")
		}
		found = true
	}
	return found, nil
}

func publishWorkspaceBlock(root *os.Root, name, marker, expected, addition string) error {
	if strings.TrimSpace(addition) == "" || strings.Contains(addition, blockPrefix) || !utf8.ValidString(addition) || strings.ContainsRune(addition, 0) {
		return errors.New("invalid workspace memory addition")
	}
	prior, file, err := openWorkspaceMarkdown(root, name)
	if err != nil {
		return err
	}
	mode := os.FileMode(0600)
	var original os.FileInfo
	if file != nil {
		defer file.Close()
		original, err = file.Stat()
		if err != nil {
			return err
		}
		mode = original.Mode().Perm()
	}
	found, err := workspaceMarker(prior, marker)
	if err != nil {
		return err
	}
	if found || string(prior) != expected {
		return errors.New("workspace Markdown changed before publication")
	}
	tempName := ".memory-" + rand.Text()
	temp, err := root.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer root.Remove(tempName)
	_, err = temp.WriteString(expected + "\n\n" + strings.TrimSpace(addition) + "\n" + markerLine(marker) + "\n")
	if err == nil {
		err = temp.Sync()
	}
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write temporary workspace Markdown: %w", err)
	}
	if original == nil {
		if err := root.Link(tempName, name); err != nil {
			return fmt.Errorf("publish new workspace Markdown: %w", err)
		}
	} else {
		current, err := root.Lstat(name)
		if err != nil || !os.SameFile(original, current) || original.Size() != current.Size() ||
			!original.ModTime().Equal(current.ModTime()) {
			return errors.New("workspace Markdown changed during publication")
		}
		if err := root.Rename(tempName, name); err != nil {
			return fmt.Errorf("replace workspace Markdown: %w", err)
		}
	}
	return syncDir(root)
}
