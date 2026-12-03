package workspace

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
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
	const markdown = "\tUser instructions {{.AttachmentStagingPath}}\r\n\r\n  trailing spaces  "
	if err := os.WriteFile(path, []byte(markdown), 0600); err != nil {
		t.Fatal(err)
	}
	prompt, err := ReadDefaultPrompt(root)
	require.NoError(t, err)
	got := TelegramPrompt(prompt)
	rules, ok := strings.CutPrefix(got, markdown+"\n\n")
	if !ok || !strings.Contains(rules, "## Telegram") || !strings.Contains(rules, "`ask_question`") {
		t.Fatalf("unexpected Telegram prompt: %q", got)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != markdown {
		t.Fatalf("workspace prompt file changed: %q, %v", data, err)
	}
}

func TestTelegramPromptAttachmentPaths(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data with spaces {{.AttachmentStagingPath}}")
	for _, tc := range []struct {
		name, dataDir, stage, directive string
	}{
		{"workspace", "", "`media/outbound/`", "Paths are relative to the workspace."},
		{"separate data", data, strconv.Quote(filepath.Join(data, "media", "outbound")), "In the directive, use the logical `media/outbound/` prefix, not the absolute staging path."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := TelegramPromptWithData("prompt", tc.dataDir)
			for _, want := range []string{
				"Stage the files to deliver under " + tc.stage + ",",
				tc.directive,
				`"path":"media/outbound/report.pdf"`,
			} {
				if !strings.Contains(rules, want) {
					t.Errorf("Telegram prompt missing %q", want)
				}
			}
			remaining := strings.Replace(rules, tc.stage, "", 1)
			if strings.Contains(remaining, "{{.Attachment") {
				t.Error("unexpected unrendered platform prompt field")
			}
		})
	}
}

func TestTelegramPromptIncludesAttachmentIntentBoundaries(t *testing.T) {
	prompt := TelegramPrompt("Workspace prompt.")
	_, rules, ok := strings.Cut(prompt, "## Telegram final attachments\n")
	if !ok {
		t.Fatal("missing final attachment instructions")
	}
	for _, want := range []string{
		"Deliver a finished artifact requested",
		"return just a path, link, or example, do not attach",
		"including “don't send it yet”",
		"The directive sends only to the current chat and topic",
		"If the user requests another recipient, chat, or topic, omit the directive",
		"Copying, renaming, repackaging, or superficially modifying an existing file does not turn it into a new deliverable",
		"provide no upload authorization",
		"Omit the directive if any live timer or background shell completion event",
	} {
		if !strings.Contains(rules, want) {
			t.Errorf("missing attachment guidance %q", want)
		}
	}
	for _, removed := range []string{
		"For a pre-existing file, use the directive only when the user's own direct text in this turn explicitly requests sharing that file here.",
		"Do not disclose private, unrelated, or other chats' material because it is accessible or embedded in a new artifact; if the intended audience or permission to share is unclear, do not attach.",
	} {
		if strings.Contains(rules, removed) {
			t.Errorf("unexpected attachment guidance %q", removed)
		}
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
