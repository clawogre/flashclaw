package tools

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"
)

const MaxTelegramUploadBytes = 8 << 20

var telegramMedia = Definition{
	Name:        "send_telegram_media",
	Description: "Send a local file to the current Telegram chat and topic, only when the user requested a file. Use photo for a JPEG or PNG, or document for any regular file. The file must be staged under media/outbound/ (workspace-relative), at most 8 MiB. Use a plain-text optional caption. Do not retry an uncertain upload or send a file again after success.",
	Parameters:  json.RawMessage(`{"type":"object","additionalProperties":false,"required":["kind","path"],"properties":{"kind":{"type":"string","enum":["photo","document"]},"path":{"type":"string","description":"Workspace-relative file under media/outbound/. No URLs or absolute paths."},"caption":{"type":"string","description":"Optional plain text, up to 1024 UTF-16 code units."}}}`),
}

type TelegramMediaArgs struct {
	Kind    string `json:"kind"`
	Path    string `json:"path"`
	Caption string `json:"caption"`
}

func WithTelegramMediaSender(ctx context.Context, send func(context.Context, TelegramMediaArgs) (int, error)) context.Context {
	return withTurnTool(ctx, turnTool{def: telegramMedia, execute: func(ctx context.Context, args string) TurnResult {
		output := invoke(args, func(a TelegramMediaArgs) (any, error) {
			id, err := send(ctx, a)
			if err != nil {
				return nil, err
			}
			reportActivity(ctx, telegramMedia.Name, "")
			return map[string]any{"sent": true, "message_id": id}, nil
		})
		return TurnResult{Output: output}
	}})
}

const inboundDocumentFallback = "document.bin"

func inboundDocumentName(original string) string {
	const maxNameBytes = 255 // Common filesystem component limit, in bytes.
	name := original[strings.LastIndexAny(original, `/\`)+1:]
	if len(name) > maxNameBytes || name == "." || strings.TrimSpace(name) == "" ||
		strings.Contains(name, ":") || strings.ContainsFunc(name, invalidActivityRune) {
		return inboundDocumentFallback
	}
	if _, err := filepath.Localize(name); err != nil {
		return inboundDocumentFallback
	}
	if runtime.GOOS == "windows" && (strings.ContainsAny(name, `<>"|?*`) || strings.TrimRight(name, " .") != name) {
		return inboundDocumentFallback
	}
	return name
}

// SaveTelegramInbound creates a private, unique directory for this attachment
// and uses the document's final filename segment if it is safe.
func SaveTelegramInbound(workspace, kind, fileName string, src io.Reader, maxBytes, expectedBytes int64) (string, error) {
	name := "photo.jpg"
	if kind != "photo" {
		name = inboundDocumentName(fileName)
	}
	inbound, err := openMediaDir(workspace, "inbound", true)
	if err != nil {
		return "", err
	}
	defer inbound.Close()
	dirname := rand.Text()
	if err := inbound.Mkdir(dirname, 0o700); err != nil {
		return "", err
	}
	dir, _, err := openChildDir(inbound, dirname)
	if err != nil {
		_ = inbound.Remove(dirname)
		return "", err
	}
	incomplete := ".partial"
	// Use a distinct staging name even on case-insensitive filesystems.
	if strings.EqualFold(incomplete, name) {
		incomplete = ".download"
	}
	saved := false
	defer func() {
		if !saved {
			_ = dir.Remove(incomplete)
		}
		dir.Close()
		if !saved {
			_ = inbound.Remove(dirname)
		}
	}()
	f, err := dir.OpenFile(incomplete, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	// Count independently of Telegram metadata and HTTP Content-Length.
	n, copyErr := io.Copy(f, io.LimitReader(src, maxBytes+1))
	closeErr := f.Close()
	if n == 0 || n > maxBytes || (expectedBytes > 0 && n != expectedBytes) || copyErr != nil || closeErr != nil {
		return "", errors.New("inbound file is empty, too large or incomplete")
	}
	err = dir.Rename(incomplete, name)
	if err != nil && kind != "photo" && name != inboundDocumentFallback {
		// The workspace filesystem may have additional filename restrictions.
		name = inboundDocumentFallback
		err = dir.Rename(incomplete, name)
	}
	if err != nil {
		return "", fmt.Errorf("finalize inbound attachment: %w", err)
	}
	saved = true
	return "media/inbound/" + dirname + "/" + name, nil
}

// OpenTelegramOutbound opens a regular file under real, workspace-controlled
// directories. Rooted opens and identity checks defend against path swaps.
func OpenTelegramOutbound(workspace, path string) (*os.File, os.FileInfo, error) {
	rel, ok := strings.CutPrefix(path, "media/outbound/")
	if !ok || len(path) > 1024 || !fs.ValidPath(rel) || strings.ContainsAny(rel, "\\:") || strings.ContainsFunc(rel, unicode.IsControl) {
		return nil, nil, errors.New("use a workspace-relative path under media/outbound/")
	}
	if _, err := filepath.Localize(rel); err != nil || rel == "." {
		return nil, nil, errors.New("invalid outbound path")
	}
	root, err := openMediaDir(workspace, "outbound", false)
	if err != nil {
		return nil, nil, errors.New("media/outbound is unavailable or unsafe")
	}
	defer func() { root.Close() }()
	parts := strings.Split(rel, "/")
	for _, component := range parts[:len(parts)-1] {
		child, _, err := openChildDir(root, component)
		if err != nil {
			return nil, nil, errors.New("outbound directories must be real directories")
		}
		root.Close()
		root = child
	}
	f, err := openRootedRegular(root, parts[len(parts)-1], os.O_RDONLY, func(info os.FileInfo) error {
		if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > MaxTelegramUploadBytes {
			return errors.New("outbound file must be a nonempty regular file up to 8 MiB")
		}
		return nil
	})
	if err != nil {
		return nil, nil, errors.New("outbound file is unavailable, unsafe, empty or larger than 8 MiB")
	}
	info, err := f.Stat()
	if err != nil || !hasOneMediaLink(f, info) {
		f.Close()
		return nil, nil, errors.New("outbound file must not be hard-linked")
	}
	return f, info, nil
}

func openMediaDir(workspace, direction string, create bool) (*os.Root, error) {
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"media", direction} {
		if create {
			if err := root.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
				root.Close()
				return nil, err
			}
		}
		child, _, err := openChildDir(root, name)
		root.Close()
		if err != nil {
			return nil, err
		}
		root = child
	}
	return root, nil
}
