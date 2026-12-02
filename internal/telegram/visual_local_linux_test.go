//go:build linux

package telegram

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

func TestLocalVisualPathBoundary(t *testing.T) {
	ctx := t.Context()
	_, fixture := testAttachmentPhotos(t)
	root, outside := t.TempDir(), t.TempDir()
	store := openContextTestStore(t)
	media := newMediaTransport(root, nil)
	media.images = vision.NewStore(root, store)
	media.dataDir = filepath.Join(root, "private-data")
	media.localVisualProtected = []string{filepath.Join(root, "custom", "state.png")}
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "folder", "valid.png"), fixture)
	write(filepath.Join(root, "folder", "bad.png"), "not an image")
	write(filepath.Join(root, "media", "inbound", "staged.png"), fixture)
	write(filepath.Join(root, "custom", "state.png"), fixture)
	write(filepath.Join(root, "custom", "resolved.png"), fixture)
	configuredAlias := filepath.Join(root, "configured")
	if err := os.Symlink(filepath.Join(root, "custom", "resolved.png"), configuredAlias); err != nil {
		t.Fatal(err)
	}
	media.localVisualProtected = append(media.localVisualProtected, configuredAlias)
	write(filepath.Join(media.dataDir, "private.png"), fixture)
	write(filepath.Join(outside, "outside.png"), fixture)
	if err := os.Symlink(filepath.Join(root, "media"), filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "outside.png"), filepath.Join(root, "link.png")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(media.dataDir, "private.png"), filepath.Join(root, "hardlink.png")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(root, "fifo.png"), 0600); err != nil {
		t.Fatal(err)
	}
	large := filepath.Join(root, "large.png")
	write(large, fixture)
	if err := os.Truncate(large, maxDownloadBytes+1); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path string
		want       error
	}{
		{"nested relative", "folder/valid.png", nil},
		{"inside absolute", filepath.Join(root, "folder", "valid.png"), nil},
		{"absolute alias", root + "/folder/../folder/valid.png", errVisualLocalPath},
		{"outside absolute", filepath.Join(outside, "outside.png"), errVisualLocalPath},
		{"traversal", "../" + filepath.Base(outside) + "/outside.png", errVisualLocalPath},
		{"network URL", "https://fixture.invalid/file.png", errVisualLocalPath},
		{"missing", "missing.png", errVisualLocalPath},
		{"directory with image name", "folder", errVisualLocalPath},
		{"FIFO", "fifo.png", errVisualLocalPath},
		{"symlink leaf", "link.png", errVisualLocalPath},
		{"symlink ancestor", "alias/inbound/staged.png", errVisualLocalPath},
		{"hardlink", "hardlink.png", errVisualLocalPath},
		{"staged", "media/inbound/staged.png", errVisualLocalPath},
		{"private layout", filepath.Join(media.dataDir, "private.png"), errVisualLocalPath},
		{"custom state", "custom/state.png", errVisualLocalPath},
		{"canonical target of configured alias", "custom/resolved.png", errVisualLocalPath},
		{"oversize", "large.png", vision.ErrSourceSafetyLimit},
		{"malformed", "folder/bad.png", vision.ErrInvalidImage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, err := media.receiveLocalVisualImage(ctx, tc.path)
			if !errors.Is(err, tc.want) || vision.IsID(id) != (tc.want == nil) {
				t.Fatalf("got valid=%t and error %v, want %v", vision.IsID(id), err, tc.want)
			}
		})
	}
}
