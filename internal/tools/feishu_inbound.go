package tools

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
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
func SaveFeishuInbound(root *os.Root, at time.Time, name string, src io.Reader, maxBytes int64, register func(string) error) (string, error) {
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
	stamp := at.Format("060102_150405")
	if err := inbound.Mkdir(stamp, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", fmt.Errorf("create Feishu timestamp directory: %w", err)
	}
	dir, _, err := openChildDir(inbound, stamp)
	if err != nil {
		return "", fmt.Errorf("open Feishu timestamp directory: %w", err)
	}
	defer dir.Close()

	stage := ".partial-" + rand.Text()
	if strings.EqualFold(stage, name) {
		return "", errors.New("inbound file staging name collision")
	}
	f, err := dir.OpenFile(stage, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("stage Feishu file: %w", err)
	}
	defer func() { _ = dir.Remove(stage) }()
	n, copyErr := io.Copy(f, io.LimitReader(src, maxBytes+1))
	closeErr := f.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return "", fmt.Errorf("write Feishu file: %w", err)
	}
	if n == 0 || n > maxBytes {
		return "", errors.New("inbound file is empty or too large")
	}
	// Link publishes without replacing a file from another chat or worker.
	if err := dir.Link(stage, name); err != nil {
		return "", fmt.Errorf("publish Feishu file: %w", err)
	}
	if err := dir.Remove(stage); err != nil {
		return "", errors.Join(fmt.Errorf("remove Feishu staging link: %w", err), dir.Remove(name))
	}
	ref := "media/inbound/" + stamp + "/" + name
	if err := register(ref); err != nil {
		return "", errors.Join(err, dir.Remove(name))
	}
	return filepath.Join(data, filepath.FromSlash(ref)), nil
}
