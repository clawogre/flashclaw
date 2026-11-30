package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadDefaultPrompt(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, defaultPromptPath)
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	const markdown = "    \u4f60\u597d\n\n- Answer in Markdown.\n"
	if err := os.WriteFile(path, []byte(markdown), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadDefaultPrompt(root)
	if err != nil || got != markdown {
		t.Fatalf("prompt was not preserved verbatim: %q, %v", got, err)
	}
}

func TestTelegramPromptAppendsEmbeddedRules(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, defaultPromptPath)
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	const markdown = "\tUser instructions\r\n\r\n  trailing spaces  "
	if err := os.WriteFile(path, []byte(markdown), 0600); err != nil {
		t.Fatal(err)
	}
	prompt, err := ReadDefaultPrompt(root)
	if err != nil {
		t.Fatal(err)
	}
	got := TelegramPrompt(prompt)
	if got != markdown+"\n\n"+telegramPrompt || !strings.Contains(telegramPrompt, "## Telegram") || !strings.Contains(telegramPrompt, "`ask_question`") {
		t.Fatalf("unexpected Telegram prompt: %q", got)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != markdown {
		t.Fatalf("workspace prompt file changed: %q, %v", data, err)
	}
}

func TestReadDefaultPromptRejectsInvalidFiles(t *testing.T) {
	for _, tt := range []struct {
		name, contents, want string
	}{
		{"missing", "", "missing prompts/DEFAULT.md"},
		{"blank", " \n\t", "non-empty UTF-8"},
		{"invalid UTF-8", "\xff", "non-empty UTF-8"},
		{"too large", strings.Repeat("x", maxPromptBytes+1), "64 KiB"},
		{"directory", "", "regular file"},
		{"symlink outside workspace", "", "inside the workspace"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, defaultPromptPath)
			if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			switch tt.name {
			case "missing":
			case "directory":
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			case "symlink outside workspace":
				outside := filepath.Join(t.TempDir(), "unrelated.md")
				if err := os.WriteFile(outside, []byte("Unrelated text"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, path); err != nil {
					t.Fatal(err)
				}
			default:
				if err := os.WriteFile(path, []byte(tt.contents), 0600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := ReadDefaultPrompt(root)
			if got != "" || err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("expected safe rejection %q, got %q, %v", tt.want, got, err)
			}
		})
	}
}
