package workspace

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadDefaultPrompt(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, defaultPromptPath)
	require.NoError(t, os.Mkdir(filepath.Dir(path), 0700))
	const markdown = "    \u4f60\u597d\n\n- Answer in Markdown.\n"
	require.NoError(t, os.WriteFile(path, []byte(markdown), 0600))
	got, err := ReadDefaultPrompt(root)
	require.NoError(t, err)
	require.Equal(t, markdown, got, "workspace prompt was not preserved verbatim")
}

func TestTelegramPromptAppendsEmbeddedRules(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, defaultPromptPath)
	require.NoError(t, os.Mkdir(filepath.Dir(path), 0700))
	const markdown = "\tUser instructions {{.AttachmentStagingPath}}\r\n\r\n  trailing spaces  "
	require.NoError(t, os.WriteFile(path, []byte(markdown), 0600))
	prompt, err := ReadDefaultPrompt(root)
	require.NoError(t, err)
	got := TelegramPrompt(prompt)
	rules, ok := strings.CutPrefix(got, markdown+"\n\n")
	require.True(t, ok, "workspace prompt was not followed by the Telegram rules")
	require.Contains(t, rules, "## Telegram")
	require.Contains(t, rules, "`ask_question`")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, markdown, string(data), "workspace prompt file changed")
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
				assert.Contains(t, rules, want)
			}
			remaining := strings.Replace(rules, tc.stage, "", 1)
			assert.NotContains(t, remaining, "{{.Attachment", "unexpected unrendered platform prompt field")
		})
	}
}

func TestTelegramPromptIncludesAttachmentIntentBoundaries(t *testing.T) {
	prompt := TelegramPrompt("Workspace prompt.")
	_, rules, ok := strings.Cut(prompt, "## Telegram final attachments\n")
	require.True(t, ok, "missing final attachment instructions")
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
		assert.Contains(t, rules, want)
	}
	for _, removed := range []string{
		"For a pre-existing file, use the directive only when the user's own direct text in this turn explicitly requests sharing that file here.",
		"Do not disclose private, unrelated, or other chats' material because it is accessible or embedded in a new artifact; if the intended audience or permission to share is unclear, do not attach.",
	} {
		assert.NotContains(t, rules, removed)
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
			require.NoError(t, os.Mkdir(filepath.Dir(path), 0700))
			switch tt.name {
			case "missing":
			case "directory":
				require.NoError(t, os.Mkdir(path, 0700))
			case "symlink outside workspace":
				outside := filepath.Join(t.TempDir(), "unrelated.md")
				require.NoError(t, os.WriteFile(outside, []byte("Unrelated text"), 0600))
				require.NoError(t, os.Symlink(outside, path))
			default:
				require.NoError(t, os.WriteFile(path, []byte(tt.contents), 0600))
			}
			got, err := ReadDefaultPrompt(root)
			require.Empty(t, got, "invalid workspace returned a prompt")
			require.ErrorContains(t, err, tt.want)
		})
	}
}
