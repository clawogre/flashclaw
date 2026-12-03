package tools

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSaveTelegramInboundSameFilename(t *testing.T) {
	ws := t.TempDir()
	const name = "同名 文档.txt"
	first, err := SaveTelegramInbound(ws, "document", name, strings.NewReader("first"), 100, 5)
	if err != nil {
		t.Fatal(err)
	}
	second, err := SaveTelegramInbound(ws, "document", name, strings.NewReader("second"), 100, 6)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(first) == filepath.Dir(second) || filepath.Base(first) != name || filepath.Base(second) != name {
		t.Fatalf("expected a separate directory for each %q, got %q and %q", name, first, second)
	}
	for path, want := range map[string]string{first: "first", second: "second"} {
		got, err := os.ReadFile(filepath.Join(ws, filepath.FromSlash(path)))
		if err != nil || string(got) != want {
			t.Errorf("saved data at %q = %q, %v", path, got, err)
		}
	}
}

func TestTelegramMediaPathConfinement(t *testing.T) {
	ws, outside := t.TempDir(), t.TempDir()
	out := filepath.Join(ws, "media", "outbound")
	if err := os.MkdirAll(filepath.Join(out, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(outside, "secret")
	if err := os.WriteFile(secret, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	okFile := filepath.Join(out, "nested", "清单.txt")
	if err := os.WriteFile(okFile, []byte("shareable data"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, _, err := OpenTelegramOutbound(ws, "media/outbound/nested/清单.txt")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil || string(data) != "shareable data" {
		t.Fatalf("good file: %q %v", data, err)
	}

	forbidden := []string{secret, "https://example.com/x", "media/outbound/../../secret", "media/outbound/./nested/清单.txt", "media/outbound//nested/清单.txt", "media/inbound/note", "media/outbound/nested", "media/outbound/a\r\nb", "media/outbound/empty", "media/outbound/huge", "media/outbound/C:secret", "media/outbound/a\\b"}
	if err := os.WriteFile(filepath.Join(out, "empty"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	huge, err := os.Create(filepath.Join(out, "huge"))
	if err != nil {
		t.Fatal(err)
	}
	truncateErr := huge.Truncate(MaxTelegramUploadBytes + 1)
	closeErr := huge.Close()
	if truncateErr != nil {
		t.Fatal(truncateErr)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	if os.Symlink(outside, filepath.Join(out, "dir_link")) == nil {
		forbidden = append(forbidden, "media/outbound/dir_link/secret")
	}
	if os.Symlink(secret, filepath.Join(out, "file_link")) == nil {
		forbidden = append(forbidden, "media/outbound/file_link")
	}
	if os.Link(secret, filepath.Join(out, "hard_link")) == nil {
		forbidden = append(forbidden, "media/outbound/hard_link")
	}
	for _, path := range forbidden {
		if f, _, err := OpenTelegramOutbound(ws, path); err == nil {
			_ = f.Close()
			t.Errorf("opened forbidden upload path %q", path)
		}
	}
	if os.Symlink(outside, filepath.Join(ws, "media", "inbound")) == nil {
		if path, err := SaveTelegramInbound(ws, "document", "../report.txt", strings.NewReader("data"), 20, 4); err == nil || path != "" {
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
	path, err := SaveTelegramInbound(data, "document", "report.txt", strings.NewReader("migrated media"), 100, 14)
	if err != nil {
		t.Fatal(err)
	}
	registry := NewWithData(work, data)
	got := registry.Execute(t.Context(), "read_file", `{"path":"`+path+`"}`)
	if !strings.Contains(got, "migrated media") {
		t.Fatalf("could not resolve historical attachment: %s", got)
	}
	if err := os.MkdirAll(filepath.Join(data, "skills", "example"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "skills", "example", "SKILL.md"), []byte("---\nname: example\ndescription: Never load this\n---\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if prompt, err := WithSkillCatalog("", registry, true); err != nil || strings.Contains(prompt, "example") {
		t.Fatalf("data/skills must not be used for skill discovery: %q, %v", prompt, err)
	}
}
