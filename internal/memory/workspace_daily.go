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

	"go.uber.org/zap"

	"flashclaw/internal/storage/sqlite"
)

func workspaceDailyMarker(epoch, version int64) string {
	return fmt.Sprintf("workspace-epoch %d %d", epoch, version)
}

// RecoverWorkspaceDaily reconciles the exact prepared commit for an authorized epoch.
// A nil root means the anchored parent was checked and the memory directory is absent.
func RecoverWorkspaceDaily(ctx context.Context, files *os.Root, store *sqlite.Store, scope sqlite.Scope, epoch sqlite.Epoch) (result error) {
	stage, outcome := "read_pending", "failed"
	var fields []zap.Field
	if epoch.PendingDay != nil {
		fields = append(fields, zap.String("day", *epoch.PendingDay))
	}
	if epoch.PendingThrough != nil {
		fields = append(fields, zap.Int64("target_through", *epoch.PendingThrough))
	}
	defer func() {
		workspaceDailyLog(ctx, scope, epoch.ID, "recover", stage, outcome, append(fields, zap.Error(result))...)
	}()
	if epoch.PendingDay == nil && epoch.PendingThrough == nil {
		outcome = "no_pending_checkpoint"
		return nil
	}
	if epoch.PendingDay == nil || epoch.PendingThrough == nil {
		return errors.New("incomplete workspace daily checkpoint")
	}
	day, through := *epoch.PendingDay, *epoch.PendingThrough
	name := day + ".md"
	if _, ok := dayFromName(name, time.UTC); !ok {
		return errors.New("invalid workspace daily checkpoint date")
	}
	clear := func(reason string) error {
		stage = "clear_preparation"
		err := store.ClearDaily(ctx, scope, epoch.ID, through, day)
		if err == nil {
			outcome = "ready_to_retry"
		}
		return workspaceDailyCheckpoint(ctx, scope, epoch, day, through, "recover", reason, false, err)
	}
	if files == nil {
		return clear("memory_directory_absent")
	}
	stage = "read_markdown"
	content, file, err := openWorkspaceMarkdown(files, name)
	if err != nil {
		return err
	}
	if file != nil {
		defer file.Close()
	}
	stage = "check_marker"
	found, err := workspaceMarker(content, workspaceDailyMarker(epoch.ID, through))
	if err != nil {
		return err
	}
	if !found {
		return clear("exact_marker_absent")
	}
	stage = "sync_markdown"
	if err := syncMemoryFile(files, file); err != nil {
		return fmt.Errorf("sync recovered workspace daily marker: %w", err)
	}
	stage = "confirm_existing_publication"
	err = store.ConfirmDaily(ctx, scope, epoch.ID, epoch.MemorizedThrough, through, day)
	if err == nil {
		outcome = "reused_publication"
	}
	return workspaceDailyCheckpoint(ctx, scope, epoch, day, through, "recover", "exact_marker_present", true, err)
}

// PublishWorkspaceDaily completes computation against expected Markdown. The caller
// serializes note publication and supplies the same snapshot given to the model.
func PublishWorkspaceDaily(ctx context.Context, files *os.Root, store *sqlite.Store, scope sqlite.Scope, epoch sqlite.Epoch, day, expected, addition string) error {
	return publishWorkspaceDaily(ctx, files, store, scope, epoch, day, expected, addition, syncDir)
}

func publishWorkspaceDaily(ctx context.Context, files *os.Root, store *sqlite.Store, scope sqlite.Scope, epoch sqlite.Epoch, day, expected, addition string, syncDirectory func(*os.Root) error) error {
	if addition == "" {
		return memorizeWorkspaceNoChange(ctx, store, scope, epoch, day, "no_addition")
	}
	fields := workspaceDailyFields(day, epoch, epoch.StableThrough)
	err := store.PrepareDaily(ctx, scope, epoch.ID, epoch.MemorizedThrough, epoch.StableThrough, day)
	if err != nil {
		workspaceDailyLog(ctx, scope, epoch.ID, "extract", "prepare_checkpoint", "failed", append(fields, zap.Error(err))...)
		return err
	}
	workspaceDailyLog(ctx, scope, epoch.ID, "extract", "prepare_checkpoint", "saved", fields...)
	marker := workspaceDailyMarker(epoch.ID, epoch.StableThrough)
	visible, err := writeWorkspaceBlock(files, day+".md", marker, expected, addition, syncDirectory)
	if err != nil {
		outcome := "not_published"
		if visible {
			outcome = "visible_durability_unconfirmed"
		}
		workspaceDailyLog(ctx, scope, epoch.ID, "extract", "publish_markdown", outcome, append(fields, zap.Error(err))...)
		return err
	}
	workspaceDailyLog(ctx, scope, epoch.ID, "extract", "publish_markdown", "published", fields...)
	err = store.ConfirmDaily(ctx, scope, epoch.ID, epoch.MemorizedThrough, epoch.StableThrough, day)
	return workspaceDailyCheckpoint(ctx, scope, epoch, day, epoch.StableThrough, "extract", "confirm_publication", true, err)
}

func openWorkspaceMarkdown(root *os.Root, name string) ([]byte, *os.File, error) {
	file, err := openMemoryRead(root, name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("open workspace Markdown: %w", err)
	}
	data, err := readMemoryBytes(file)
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
	_, err := writeWorkspaceBlock(root, name, marker, expected, addition, syncDir)
	return err
}

var errWorkspaceMarkdownChanged = errors.New("workspace Markdown changed before publication")
var errWorkspaceMarkdownReplaced = errors.New("workspace Markdown changed during publication")
var errWorkspaceTempWrite = errors.New("write temporary workspace Markdown")

// writeWorkspaceBlock reports whether the final name was installed, even if
// the directory sync needed for crash durability failed afterward.
func writeWorkspaceBlock(root *os.Root, name, marker, expected, addition string, syncDirectory func(*os.Root) error) (visible bool, err error) {
	if strings.TrimSpace(addition) == "" || strings.Contains(addition, blockPrefix) || !utf8.ValidString(addition) || strings.ContainsRune(addition, 0) {
		return false, errors.New("invalid workspace memory addition")
	}
	prior, file, err := openWorkspaceMarkdown(root, name)
	if err != nil {
		return false, err
	}
	mode := os.FileMode(0600)
	var original os.FileInfo
	if file != nil {
		defer file.Close()
		original, err = file.Stat()
		if err != nil {
			return false, err
		}
		mode = original.Mode().Perm()
	}
	found, err := workspaceMarker(prior, marker)
	if err != nil {
		return false, err
	}
	if found || string(prior) != expected {
		return false, errWorkspaceMarkdownChanged
	}
	tempName := ".memory-" + rand.Text()
	temp, err := root.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errWorkspaceTempWrite, err)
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
		return false, fmt.Errorf("%w: %w", errWorkspaceTempWrite, err)
	}
	if original == nil {
		if err := root.Link(tempName, name); err != nil {
			return false, fmt.Errorf("publish new workspace Markdown: %w", err)
		}
	} else {
		current, err := root.Lstat(name)
		if err != nil || !os.SameFile(original, current) || original.Size() != current.Size() ||
			!original.ModTime().Equal(current.ModTime()) {
			return false, errWorkspaceMarkdownReplaced
		}
		if err := root.Rename(tempName, name); err != nil {
			return false, fmt.Errorf("replace workspace Markdown: %w", err)
		}
	}
	return true, syncDirectory(root)
}
