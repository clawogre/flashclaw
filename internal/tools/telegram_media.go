package tools

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"
)

// MaxTelegramUploadBytes is the hosted Bot API sendDocument limit.
// https://core.telegram.org/bots/api#senddocument
const MaxTelegramUploadBytes = 50_000_000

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

// SaveTelegramInbound publishes a complete attachment under the given second.
// fallbackStem is a generated name for an unnamed ordinary video only.
// If track is set, the caller must finish the staged file with the receipt outcome.
func SaveTelegramInbound(workspace string, at time.Time, kind, fileName, fallbackStem string, src io.Reader, maxBytes, expectedBytes int64, admit func(string) error, track func(func(bool))) (string, error) {
	var name string
	useDocumentName := false
	switch kind {
	case "photo":
		name = "photo.jpg"
	case "voice":
		switch ext := strings.ToLower(filepath.Ext(fileName)); ext {
		case ".oga", ".ogg", ".opus", ".m4a", ".mp3":
			name = "voice" + ext
		default:
			name = "voice.bin"
		}
	case "video", "video_note":
		ext := strings.ToLower(filepath.Ext(fileName))
		switch ext {
		case ".mp4", ".mov", ".webm", ".mkv", ".m4v", ".avi":
		default:
			ext = ".bin"
		}
		name = kind + ext
		if kind == "video" {
			if fallbackStem != "" {
				if candidate := fallbackStem + ext; inboundDocumentName(candidate) == candidate {
					name = candidate
				}
			} else if ext != ".bin" {
				if original := inboundDocumentName(fileName); original != inboundDocumentFallback {
					name = original
				}
			}
		}
	default:
		useDocumentName = true
		name = inboundDocumentName(fileName)
	}
	inbound, err := openMediaDir(workspace, "inbound", true)
	if err != nil {
		return "", err
	}
	defer inbound.Close()
	return publishInbound(inbound, at, name, src, maxBytes, expectedBytes, useDocumentName, admit, nil, track)
}

// OpenTelegramOutbound opens the original file, resolving relative names from
// base. Walking from the volume root also checks ancestors of that base.
func OpenTelegramOutbound(base, path string) (*os.File, os.FileInfo, error) {
	f, info, err := OpenOutboundOriginal(base, path, MaxTelegramUploadBytes)
	if errors.Is(err, errOutboundOriginalUnavailable) || errors.Is(err, ErrOutboundOriginalTooLarge) {
		return nil, nil, errors.New("outbound file is unavailable, unsafe, empty or larger than 50 MB")
	}
	return f, info, err
}

// OpenOutboundOriginal accepts the same local paths as OpenTelegramOutbound,
// with a caller-supplied per-file limit.
func OpenOutboundOriginal(base, path string, maxBytes int64) (*os.File, os.FileInfo, error) {
	volume := filepath.VolumeName(path)
	absolute := filepath.IsAbs(path)
	rel := path
	if absolute {
		rel = strings.TrimPrefix(path[len(volume):], "/")
	}
	if len(path) > 1024 || (volume != "" && (!absolute || len(volume) != 2 || volume[1] != ':')) {
		return nil, nil, errors.New("use an original local file path without traversal")
	}
	local, err := validateOutboundPath(rel)
	if err != nil {
		return nil, nil, err
	}
	if !absolute {
		if base == "" {
			return nil, nil, errors.New("attachment workspace is unavailable")
		}
		path, err = filepath.Abs(filepath.Join(base, local))
		if err != nil {
			return nil, nil, fmt.Errorf("resolve attachment path: %w", err)
		}
		volume = filepath.VolumeName(path)
		rel = filepath.ToSlash(path[len(volume)+1:])
	}
	root, err := os.OpenRoot(volume + string(filepath.Separator))
	if err != nil {
		return nil, nil, fmt.Errorf("open attachment volume: %w", err)
	}
	defer func() { _ = root.Close() }()
	return openOutboundOriginal(root, rel, maxBytes)
}

// OpenOutboundOriginalAt resolves a relative original against a borrowed root.
func OpenOutboundOriginalAt(root *os.Root, rel string, maxBytes int64) (*os.File, os.FileInfo, error) {
	if _, err := validateOutboundPath(rel); err != nil {
		return nil, nil, err
	}
	return openOutboundOriginal(root, rel, maxBytes)
}

func validateOutboundPath(rel string) (string, error) {
	if len(rel) > 1024 || rel == "." || !fs.ValidPath(rel) || strings.ContainsAny(rel, "\\:") || strings.ContainsFunc(rel, unicode.IsControl) {
		return "", errors.New("use an original local file path without traversal")
	}
	local, err := filepath.Localize(rel)
	if err != nil {
		return "", errors.New("invalid attachment path")
	}
	if runtime.GOOS == "windows" {
		for component := range strings.SplitSeq(rel, "/") {
			if strings.TrimRight(component, " .") != component {
				return "", errors.New("attachment path has an ambiguous Windows component")
			}
		}
	}
	return local, nil
}

var (
	errOutboundOriginalUnavailable = errors.New("outbound original is unavailable, unsafe or empty")
	ErrOutboundOriginalTooLarge    = errors.New("outbound original exceeds the upload limit")
)

func openOutboundOriginal(root *os.Root, rel string, maxBytes int64) (*os.File, os.FileInfo, error) {
	var child *os.Root
	defer func() {
		if child != nil {
			_ = child.Close()
		}
	}()
	parts := strings.Split(rel, "/")
	for _, component := range parts[:len(parts)-1] {
		next, _, err := openChildDir(root, component)
		if err != nil {
			return nil, nil, errors.New("outbound directories must be real directories")
		}
		if child != nil {
			_ = child.Close()
		}
		child, root = next, next
	}
	f, err := openRootedRegular(root, parts[len(parts)-1], os.O_RDONLY, func(info os.FileInfo) error {
		if !info.Mode().IsRegular() || info.Size() <= 0 {
			return errOutboundOriginalUnavailable
		}
		if info.Size() > maxBytes {
			return ErrOutboundOriginalTooLarge
		}
		return nil
	})
	if errors.Is(err, ErrOutboundOriginalTooLarge) {
		return nil, nil, err
	}
	if err != nil {
		return nil, nil, errOutboundOriginalUnavailable
	}
	info, err := f.Stat()
	if err != nil || !hasOneMediaLink(f, info) {
		_ = f.Close()
		return nil, nil, errors.New("outbound file must not be hard-linked")
	}
	return f, info, nil
}

func openMediaDir(workspace, direction string, create bool) (*os.Root, error) {
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil, err
	}
	return openMediaSubdir(root, direction, create)
}

// openMediaSubdir takes ownership of root.
func openMediaSubdir(root *os.Root, direction string, create bool) (*os.Root, error) {
	for _, name := range []string{"media", direction} {
		if create {
			if err := root.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
				_ = root.Close()
				return nil, err
			}
		}
		child, _, err := openChildDir(root, name)
		_ = root.Close()
		if err != nil {
			return nil, err
		}
		root = child
	}
	return root, nil
}

// CheckTelegramInbound verifies that a saved metadata path still names a readable staged file.
func CheckTelegramInbound(workspace, path string) error {
	if filepath.IsAbs(path) {
		base, err := filepath.Abs(workspace)
		if err != nil {
			return err
		}
		path, err = filepath.Rel(base, path)
		if err != nil {
			return err
		}
	}
	path = filepath.ToSlash(path)
	name, ok := strings.CutPrefix(path, "media/inbound/")
	if !ok || !fs.ValidPath(name) {
		return errors.New("invalid inbound path")
	}
	dir, leaf, ok := strings.Cut(name, "/")
	if !ok || strings.Contains(leaf, "/") {
		return errors.New("invalid inbound file")
	}
	root, err := openMediaDir(workspace, "inbound", false)
	if err != nil {
		return err
	}
	defer root.Close()
	child, _, err := openChildDir(root, dir)
	if err != nil {
		return err
	}
	defer child.Close()
	f, err := openRootedRegular(child, leaf, os.O_RDONLY, func(info os.FileInfo) error {
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return errors.New("unavailable inbound file")
		}
		return nil
	})
	if err != nil {
		return err
	}
	return f.Close()
}
