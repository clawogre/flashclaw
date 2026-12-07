package tools

import (
	"crypto/rand"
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
// and chooses a safe local filename.
func SaveTelegramInbound(workspace, kind, fileName string, src io.Reader, maxBytes, expectedBytes int64) (string, error) {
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
		switch ext := strings.ToLower(filepath.Ext(fileName)); ext {
		case ".mp4", ".mov", ".webm", ".mkv", ".m4v", ".avi":
			name = kind + ext
		default:
			name = kind + ".bin"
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
		_ = dir.Close()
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
	if err != nil && useDocumentName && name != inboundDocumentFallback {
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

// OpenTelegramOutbound opens the original file, resolving relative names from
// base. Walking from the volume root also checks ancestors of that base.
func OpenTelegramOutbound(base, path string) (*os.File, os.FileInfo, error) {
	volume := filepath.VolumeName(path)
	absolute := filepath.IsAbs(path)
	rel := path
	if absolute {
		rel = strings.TrimPrefix(path[len(volume):], "/")
	}
	if len(path) > 1024 || (volume != "" && (!absolute || len(volume) != 2 || volume[1] != ':')) ||
		rel == "." || !fs.ValidPath(rel) || strings.ContainsAny(rel, "\\:") || strings.ContainsFunc(rel, unicode.IsControl) {
		return nil, nil, errors.New("use an original local file path without traversal")
	}
	local, err := filepath.Localize(rel)
	if err != nil {
		return nil, nil, errors.New("invalid attachment path")
	}
	if runtime.GOOS == "windows" {
		for component := range strings.SplitSeq(rel, "/") {
			if strings.TrimRight(component, " .") != component {
				return nil, nil, errors.New("attachment path has an ambiguous Windows component")
			}
		}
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
	parts := strings.Split(rel, "/")
	for _, component := range parts[:len(parts)-1] {
		child, _, err := openChildDir(root, component)
		if err != nil {
			return nil, nil, errors.New("outbound directories must be real directories")
		}
		_ = root.Close()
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
