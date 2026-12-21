package tools

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"flashclaw/internal/generatedid"
)

// ValidFeishuInboundName accepts a single filename that can be preserved verbatim.
func ValidFeishuInboundName(name string) bool {
	if name == inboundDocumentFallback {
		return true
	}
	return !strings.ContainsAny(name, "/\\") && inboundDocumentName(name) == name
}

// SaveFeishuInbound stages a file in the workspace data root and publishes it
// only once complete. The caller must register it before handing out the path.
func SaveFeishuInbound(root *os.Root, at time.Time, name string, src io.Reader, maxBytes int64, admit, register func(string) error) (string, error) {
	return saveFeishuInbound(root, at, name, src, maxBytes, 0, admit, register)
}

// SaveFeishuInboundStream atomically saves a complete response without an
// application size cap, checking the transport's length when known.
func SaveFeishuInboundStream(root *os.Root, at time.Time, name string, src io.Reader, expectedBytes int64, admit, register func(string) error) (string, error) {
	return saveFeishuInbound(root, at, name, src, -1, expectedBytes, admit, register)
}

func saveFeishuInbound(root *os.Root, at time.Time, name string, src io.Reader, maxBytes, expectedBytes int64, admit, register func(string) error) (string, error) {
	if register == nil {
		return "", errors.New("missing Feishu file registration callback")
	}
	if !ValidFeishuInboundName(name) {
		return "", errors.New("invalid Feishu filename")
	}
	data, err := filepath.Abs(root.Name())
	if err != nil {
		return "", fmt.Errorf("resolve Feishu data path: %w", err)
	}
	base, err := root.OpenRoot(".")
	if err != nil {
		return "", fmt.Errorf("open Feishu data root: %w", err)
	}
	inbound, err := openMediaSubdir(base, "inbound", true)
	if err != nil {
		return "", fmt.Errorf("open Feishu inbound directory: %w", err)
	}
	defer inbound.Close()
	ref, err := publishInbound(inbound, at, name, src, maxBytes, expectedBytes, false, admit, register, nil)
	if err != nil {
		return "", err
	}
	return filepath.Join(data, filepath.FromSlash(ref)), nil
}

func publishInbound(inbound *os.Root, at time.Time, name string, src io.Reader, maxBytes, expectedBytes int64, documentFallback bool, admit, register func(string) error, track func(func(bool))) (string, error) {
	stamp := at.Format("060102_150405")
	if err := inbound.Mkdir(stamp, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", fmt.Errorf("create inbound timestamp directory: %w", err)
	}
	dir, _, err := openChildDir(inbound, stamp)
	if err != nil {
		return "", fmt.Errorf("open inbound timestamp directory: %w", err)
	}
	handedOff := false
	defer func() {
		if !handedOff {
			_ = dir.Close()
		}
	}()

	stage := generatedid.New(generatedid.TempFile)
	if strings.EqualFold(stage, name) {
		return "", errors.New("inbound file staging name collision")
	}
	f, err := dir.OpenFile(stage, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("stage inbound file: %w", err)
	}
	defer func() {
		if !handedOff {
			_ = dir.Remove(stage)
		}
	}()
	if maxBytes >= 0 {
		src = io.LimitReader(src, maxBytes+1)
	}
	n, copyErr := io.Copy(f, src)
	info, statErr := f.Stat()
	closeErr := f.Close()
	if err := errors.Join(copyErr, statErr, closeErr); err != nil {
		return "", fmt.Errorf("write inbound file: %w", err)
	}
	if n == 0 || (maxBytes >= 0 && n > maxBytes) || (expectedBytes > 0 && n != expectedBytes) {
		return "", errors.New("inbound file is empty, too large or incomplete")
	}
	prefix := "media/inbound/" + stamp + "/"
	if admit != nil {
		if err := admit(prefix + name); err != nil {
			return "", err
		}
	}
	// Link publishes without replacing a file from another chat or worker.
	err = dir.Link(stage, name)
	if err != nil && !errors.Is(err, fs.ErrExist) && documentFallback && name != inboundDocumentFallback {
		// The filesystem may impose additional filename restrictions.
		name = inboundDocumentFallback
		if admit != nil {
			if err := admit(prefix + name); err != nil {
				return "", err
			}
		}
		err = dir.Link(stage, name)
	}
	if err != nil {
		return "", fmt.Errorf("publish inbound file: %w", err)
	}
	removePublished := func() error {
		current, err := dir.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || !os.SameFile(info, current) {
			return err
		}
		return dir.Remove(name)
	}
	ref := prefix + name
	if track != nil {
		// Keep the staging link alive so the file identity cannot be reused
		// before the receipt succeeds or the new destination is rolled back.
		handedOff = true
		track(func(committed bool) {
			defer dir.Close()
			defer dir.Remove(stage)
			if !committed {
				_ = removePublished()
			}
		})
		return ref, nil
	}
	if err := dir.Remove(stage); err != nil {
		return "", errors.Join(fmt.Errorf("remove inbound staging link: %w", err), removePublished())
	}
	if register != nil {
		if err := register(ref); err != nil {
			return "", errors.Join(err, removePublished())
		}
	}

	return ref, nil
}
