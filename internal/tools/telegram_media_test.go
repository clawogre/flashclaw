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

func TestSaveTelegramInboundPreservesPublishError(t *testing.T) {
	stage := t.TempDir()
	t.Setenv("TMPDIR", stage)
	var admitted []string
	const name = "report.txt"
	at := time.Date(2026, 12, 7, 15, 4, 5, 0, time.UTC)
	_, err := SaveTelegramInbound(t.TempDir(), at, "document", name, "", strings.NewReader("data"), 100, 4, func(ref string) error {
		admitted = append(admitted, ref)
		dir := filepath.Join(stage, "flashclaw")
		files, err := os.ReadDir(dir)
		require.NoError(t, err)
		if len(admitted) == 1 {
			require.Len(t, files, 1)
			require.NoError(t, os.Remove(filepath.Join(dir, files[0].Name())))
		}
		return nil
	}, nil)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorContains(t, err, "publish inbound file")
	require.Equal(t, []string{"media/inbound/261207_150405/" + name}, admitted)
}

func openTestDataRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	return root
}

func TestInboundDirectoryMustNotBeLinked(t *testing.T) {
	ws, outside := t.TempDir(), t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(ws, "media"), 0700))
	if err := os.Symlink(outside, filepath.Join(ws, "media", "inbound")); err != nil {
		t.Skip(err)
	}
	_, err := SaveTelegramInbound(ws, time.Now(), "document", "report.txt", "", strings.NewReader("data"), 20, 4, nil, nil)
	require.Error(t, err)
	entries, err := os.ReadDir(outside)
	require.NoError(t, err)
	require.Empty(t, entries)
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

func TestOutboundLocalOriginal(t *testing.T) {
	workspace, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	disk := filepath.Join(home, "daily")
	require.NoError(t, os.MkdirAll(filepath.Join(disk, "nested"), 0700))
	doc := filepath.Join(disk, "report.txt")
	require.NoError(t, os.WriteFile(doc, []byte("original"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "empty"), nil, 0600))
	check := func(name string, want string) {
		t.Helper()
		f, _, err := OpenOutboundOriginal(workspace, name, 8)
		require.NoError(t, err, name)
		defer f.Close()
		data, err := io.ReadAll(f)
		require.NoError(t, err)
		require.Equal(t, want, string(data))
	}
	check("empty", "")
	check("~/daily/report.txt", "original")
	check(filepath.ToSlash(doc), "original")
	_, _, err := OpenOutboundOriginal(workspace, doc, 7)
	require.ErrorIs(t, err, ErrOutboundOriginalTooLarge)
	_, _, err = OpenOutboundOriginal(workspace, disk, 100)
	require.Error(t, err)
	t.Run("links", func(t *testing.T) {
		if err := os.Symlink(filepath.Join(disk, "nested"), filepath.Join(workspace, "projects")); err != nil {
			t.Skip(err)
		}
		check("./projects//../report.txt", "original")
		require.NoError(t, os.Symlink(doc, filepath.Join(workspace, "latest.txt")))
		check("latest.txt", "original")
		if err := os.Link(doc, filepath.Join(disk, "archive.txt")); err != nil {
			t.Skip(err)
		}
		check("~/daily/archive.txt", "original")
	})
	t.Run("long path", func(t *testing.T) {
		dir := workspace
		for len(dir)-len(workspace) < 1025 {
			dir = filepath.Join(dir, strings.Repeat("a", 90))
		}
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Skip(err)
		}
		p := filepath.Join(dir, "report.txt")
		require.NoError(t, os.WriteFile(p, []byte("original"), 0600))
		check(p, "original")
	})
	t.Run("managed root", func(t *testing.T) {
		dir := filepath.Join(workspace, "media", "outbound")
		require.NoError(t, os.MkdirAll(dir, 0700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "managed.txt"), []byte("original"), 0600))
		if err := os.Symlink("managed.txt", filepath.Join(dir, "current")); err != nil {
			t.Skip(err)
		}
		check("media/outbound/current", "original")
		root := openTestDataRoot(t, workspace)
		f, _, err := OpenOutboundOriginalAt(root, "media/outbound/current", 8)
		require.NoError(t, err)
		require.NoError(t, f.Close())
		require.NoError(t, os.Symlink(disk, filepath.Join(dir, "outside")))
		_, _, err = OpenOutboundOriginalAt(root, "media/outbound/outside/report.txt", 8)
		require.Error(t, err)
	})
}
