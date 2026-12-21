package tools

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSaveTelegramInboundSameFilename(t *testing.T) {
	ws := t.TempDir()
	const name = "同名 文档.txt"
	at := time.Date(2026, 12, 7, 15, 4, 5, 0, time.UTC)
	first, err := SaveTelegramInbound(ws, at, "document", name, "", strings.NewReader("first"), 100, 5, nil, nil)
	require.NoError(t, err)
	require.Equal(t, "media/inbound/261207_150405/"+name, first)
	_, err = SaveFeishuInbound(openTestDataRoot(t, ws), at, name, strings.NewReader("second"), 100, nil, func(string) error {
		t.Error("colliding file reached registration")
		return nil
	})
	require.ErrorIs(t, err, os.ErrExist)
	_, err = SaveTelegramInbound(ws, at, "document", name, "", strings.NewReader("second"), 100, 6, nil, nil)
	require.ErrorIs(t, err, os.ErrExist)
	got, err := os.ReadFile(filepath.Join(ws, filepath.FromSlash(first)))
	require.NoError(t, err)
	require.Equal(t, "first", string(got))
	entries, err := os.ReadDir(filepath.Join(ws, filepath.Dir(first)))
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

func openTestDataRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	return root
}

func TestTelegramMediaRejectsUnsafePaths(t *testing.T) {
	ws, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	outside, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	out := filepath.Join(ws, "media", "outbound")
	require.NoError(t, os.MkdirAll(filepath.Join(out, "nested"), 0o700))
	secret := filepath.Join(outside, "secret")
	require.NoError(t, os.WriteFile(secret, []byte("private"), 0o600))
	okFile := filepath.Join(out, "nested", "清单.txt")
	require.NoError(t, os.WriteFile(okFile, []byte("shareable data"), 0o600))
	f, _, err := OpenTelegramOutbound(ws, "media/outbound/nested/清单.txt")
	require.NoError(t, err)
	data, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil || string(data) != "shareable data" {
		t.Fatalf("good file: %q %v", data, err)
	}

	forbidden := []string{
		"https://example.com/x",
		"//example.com/file",
		"media/outbound/../../secret",
		"media/outbound/./nested/清单.txt",
		"media/outbound//nested/清单.txt",
		"media/outbound/nested",
		"media/outbound/a\r\nb",
		"media/outbound/empty",
		"media/outbound/huge",
		"media/outbound/C:secret",
		"media/outbound/a\\b",
		filepath.ToSlash(out) + "/nested/../nested/清单.txt",
		filepath.ToSlash(out) + "//nested/清单.txt",
	}
	require.NoError(t, os.WriteFile(filepath.Join(out, "empty"), nil, 0o600))
	huge, err := os.Create(filepath.Join(out, "huge"))
	require.NoError(t, err)
	truncateErr := huge.Truncate(MaxTelegramUploadBytes + 1)
	closeErr := huge.Close()
	require.NoError(t, truncateErr)
	require.NoError(t, closeErr)

	for _, path := range forbidden {
		if f, _, err := OpenTelegramOutbound(ws, path); err == nil {
			_ = f.Close()
			t.Errorf("opened forbidden upload path %q", path)
		}
	}
	for _, tc := range []struct {
		name, target, suffix string
		link                 func(string, string) error
	}{
		{name: "directory symlink", target: outside, suffix: "/secret", link: os.Symlink},
		{name: "file symlink", target: secret, link: os.Symlink},
		{name: "hard link", target: secret, link: os.Link},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const rel = "media/outbound/link"
			path := filepath.Join(ws, filepath.FromSlash(rel))
			if err := tc.link(tc.target, path); err != nil {
				t.Skipf("cannot create link fixture: %v", err)
			}
			defer os.Remove(path)
			for _, candidate := range []string{rel + tc.suffix, filepath.ToSlash(path) + tc.suffix} {
				f, _, err := OpenTelegramOutbound(ws, candidate)
				if f != nil {
					_ = f.Close()
				}
				require.Error(t, err, "opened linked path %q", candidate)
			}
		})
	}
	if os.Symlink(outside, filepath.Join(ws, "media", "inbound")) == nil {
		if path, err := SaveTelegramInbound(ws, time.Now(), "document", "../report.txt", "", strings.NewReader("data"), 20, 4, nil, nil); err == nil || path != "" {
			t.Errorf("saved inbound through symlink: %q %v", path, err)
		}
		entries, err := os.ReadDir(outside)
		if err != nil || len(entries) != 1 || entries[0].Name() != "secret" {
			t.Fatalf("inbound save reached the symlink target: %v, %v", entries, err)
		}
	}
	ws2 := t.TempDir()
	if os.Symlink(filepath.Join(ws, "media"), filepath.Join(ws2, "media")) == nil {
		if f, _, err := OpenTelegramOutbound(ws2, "media/outbound/nested/清单.txt"); err == nil {
			_ = f.Close()
			t.Error("opened through symlink at media root")
		}
	}
}

func TestSplitRegistryResolvesHistoricalInboundButNotSkillData(t *testing.T) {
	work, data := t.TempDir(), t.TempDir()
	path, err := SaveTelegramInbound(data, time.Now(), "document", "report.txt", "", strings.NewReader("migrated media"), 100, 14, nil, nil)
	require.NoError(t, err)
	registry := NewWithData(work, data)
	got := registry.Execute(t.Context(), "read_file", `{"path":"`+path+`"}`)
	require.Contains(t, got, "migrated media", "could not resolve historical attachment: %s", got)
	require.NoError(t, os.MkdirAll(filepath.Join(data, "skills", "example"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(data, "skills", "example", "SKILL.md"), []byte("---\nname: example\ndescription: Never load this\n---\n"), 0600))
	if prompt, err := WithSkillCatalog("", registry, true); err != nil || strings.Contains(prompt, "example") {
		t.Fatalf("data/skills must not be used for skill discovery: %q, %v", prompt, err)
	}
}

func TestSaveTelegramVideoPreservesFirstSameName(t *testing.T) {
	data := t.TempDir()
	at := time.Date(2026, 12, 7, 15, 4, 5, 0, time.UTC)
	ref, err := SaveTelegramInbound(data, at, "video", "clip.mp4", "", strings.NewReader("first"), 100, 5, nil, nil)
	require.NoError(t, err)
	require.Equal(t, "media/inbound/261207_150405/clip.mp4", ref)
	_, err = SaveTelegramInbound(data, at, "video", "clip.mp4", "", strings.NewReader("second"), 100, 6, nil, nil)
	require.ErrorIs(t, err, os.ErrExist)
	path := filepath.Join(data, filepath.FromSlash(ref))
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "first", string(body))
	entries, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

func TestOutboundWorkDirectoryAlias(t *testing.T) {
	layout, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	workspace, home, disk := filepath.Join(layout, "workspace"), filepath.Join(layout, "home"), filepath.Join(layout, "disk")
	for _, d := range []string{workspace, home, filepath.Join(disk, "day")} {
		require.NoError(t, os.MkdirAll(d, 0700))
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	document := filepath.Join(disk, "day", "report.txt")
	require.NoError(t, os.WriteFile(document, []byte("original"), 0600))
	for _, dir := range []string{workspace, home} {
		if err := os.Symlink(disk, filepath.Join(dir, "work")); err != nil {
			t.Skipf("directory symlink unavailable: %v", err)
		}
	}
	for _, name := range []string{"work/day/report.txt", filepath.ToSlash(filepath.Join(workspace, "work", "day", "report.txt")), filepath.ToSlash(filepath.Join(home, "work", "day", "report.txt"))} {
		f, info, err := OpenOutboundOriginal(workspace, name, 8)
		require.NoError(t, err)
		got, err := io.ReadAll(f)
		require.NoError(t, f.Close())
		require.NoError(t, err)
		require.Equal(t, "original", string(got))
		want, err := os.Stat(document)
		require.NoError(t, err)
		require.True(t, os.SameFile(want, info))
	}
	_, _, err = OpenOutboundOriginal(workspace, "work/day/report.txt", 7)
	require.ErrorIs(t, err, ErrOutboundOriginalTooLarge)
	require.NoError(t, os.Symlink(filepath.Join(disk, "day"), filepath.Join(disk, "alias")))
	require.NoError(t, os.Symlink(document, filepath.Join(disk, "report-link")))
	require.NoError(t, os.Symlink(disk, filepath.Join(workspace, "work-copy")))
	for _, name := range []string{"work/alias/report.txt", "work/report-link", "work-copy/day/report.txt", "work/day/../day/report.txt"} {
		f, _, err := OpenOutboundOriginal(workspace, name, 8)
		if f != nil {
			_ = f.Close()
		}
		require.Error(t, err, name)
	}
}
