package tools

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type WriteArgs struct {
	Path            string  `json:"path"`
	Content         *string `json:"content"`
	StartLine       *int    `json:"start_line"`
	StartChar       *int    `json:"start_char"`
	StartText       *string `json:"start_text"`
	Create          bool    `json:"create"`
	Overwrite       bool    `json:"overwrite"`
	ExpectedVersion *string `json:"expected_version"`
}

type writeResult struct {
	Version string `json:"version"`
	Created bool   `json:"created"`
}

var reservedWorkspacePaths = [...]string{"flashclaw.yaml", "prompts", "skills"}

func writeFile(workspace string, a WriteArgs) (any, error) {
	parts, err := writePath(a.Path)
	if err != nil {
		return nil, err
	}
	pos := position{a.StartLine, a.StartChar, a.StartText}
	if err := pos.validate(); err != nil {
		return nil, err
	}
	if a.Content == nil {
		return nil, errors.New("content is required")
	}
	if len(*a.Content) > maxFileBytes {
		return nil, errors.New("content exceeds the 1 MiB byte limit")
	}
	if err := checkText(*a.Content); err != nil {
		return nil, fmt.Errorf("invalid content: %w", err)
	}
	switch {
	case a.Create && (a.Overwrite || pos.present() || a.ExpectedVersion != nil):
		return nil, errors.New("create cannot be combined with overwrite, a starting position or expected_version")
	case a.Overwrite && pos.present():
		return nil, errors.New("overwrite cannot be combined with a starting position")
	case !a.Create && !a.Overwrite && !pos.present():
		return nil, errors.New("choose a starting position, create=true or overwrite=true")
	case !a.Create && (a.ExpectedVersion == nil || !validVersionToken(*a.ExpectedVersion)):
		return nil, errors.New("expected_version must be exactly eight lowercase hexadecimal characters")
	}

	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	protected, err := protectedIdentities(root)
	if err != nil {
		return nil, err
	}
	parents, name := parts[:len(parts)-1], parts[len(parts)-1]
	parent, err := openWriteParent(root, parents, protected)
	if err != nil {
		return nil, err
	}
	defer parent.Close()

	var original os.FileInfo
	var priorDigest [sha256.Size]byte
	next := *a.Content
	mode := os.FileMode(0600)
	if a.Create {
		if _, err := parent.Lstat(name); !errors.Is(err, fs.ErrNotExist) {
			if err != nil {
				return nil, err
			}
			return nil, errors.New("create requires a missing file")
		}
	} else {
		priorInfo, err := parent.Lstat(name)
		if err != nil {
			return nil, err
		}
		if matchesProtected(priorInfo, protected) {
			return nil, errors.New("path aliases a reserved workspace location")
		}
		prior, info, err := readRootedText(parent, name)
		if err != nil {
			return nil, err
		}
		if matchesProtected(info, protected) {
			return nil, errors.New("path aliases a reserved workspace location")
		}
		original = info
		priorDigest = sha256.Sum256(prior)
		if versionToken(priorDigest) != *a.ExpectedVersion {
			return nil, errors.New("write conflict: expected_version does not match the current file; read it again")
		}
		mode = original.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
		if !a.Overwrite {
			if len(prior)+len(next) > maxFileBytes {
				return nil, errors.New("result would exceed the 1 MiB byte limit")
			}
			text := string(prior)
			offset, err := pos.offset(text, true)
			if err != nil {
				return nil, err
			}
			next = text[:offset] + next + text[offset:]
		}
	}

	tmpName, tmp, err := openWriteTemp(parent)
	if err != nil {
		return nil, err
	}
	defer parent.Remove(tmpName)
	defer tmp.Close()
	if _, err := io.WriteString(tmp, next); err != nil {
		return nil, err
	}
	if err := tmp.Chmod(mode); err != nil {
		return nil, err
	}
	if err := tmp.Sync(); err != nil {
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}

	// Registry serializes its own writes. These checks catch observable changes
	// by other processes, but a portable filesystem rename is not an external CAS.
	latestProtected, err := protectedIdentities(root)
	if err != nil {
		return nil, err
	}
	if !sameWriteParent(root, parents, latestProtected, parent) {
		return nil, errors.New("write conflict: parent directory changed")
	}
	if a.Create {
		// Link installs the already-written file without ever replacing an entry
		// another process may have created since Lstat.
		if err := parent.Link(tmpName, name); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return nil, errors.New("write conflict: path is no longer missing")
			}
			return nil, err
		}
	} else {
		current, info, err := readRootedText(parent, name)
		if err != nil || !os.SameFile(original, info) || original.Mode() != info.Mode() || sha256.Sum256(current) != priorDigest || matchesProtected(info, latestProtected) {
			return nil, errors.New("write conflict: file changed before replacement; read it again")
		}
		if err := parent.Rename(tmpName, name); err != nil {
			return nil, err
		}
	}
	return writeResult{Version: versionToken(sha256.Sum256([]byte(next))), Created: a.Create}, nil
}

func writePath(path string) ([]string, error) {
	if path == "." || !fs.ValidPath(path) || strings.ContainsAny(path, "\\:\x00") {
		return nil, errors.New("path must be a safe workspace-relative file path")
	}
	if _, err := filepath.Localize(path); err != nil {
		return nil, errors.New("path must be a safe workspace-relative file path")
	}
	parts := strings.Split(path, "/")
	for _, name := range reservedWorkspacePaths {
		if strings.EqualFold(strings.TrimRight(parts[0], ". "), name) {
			return nil, errors.New("path is reserved and cannot be written")
		}
	}
	return parts, nil
}

func validVersionToken(s string) bool {
	if len(s) != 8 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func protectedIdentities(root *os.Root) ([]os.FileInfo, error) {
	var protected []os.FileInfo
	for _, name := range reservedWorkspacePaths {
		info, err := root.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			info, err = root.Stat(name)
			if err != nil {
				return nil, fmt.Errorf("cannot verify reserved workspace path %s: %w", name, err)
			}
		}
		protected = append(protected, info)
	}
	return protected, nil
}

func matchesProtected(info os.FileInfo, protected []os.FileInfo) bool {
	for _, item := range protected {
		if os.SameFile(info, item) {
			return true
		}
	}
	return false
}

func openWriteParent(root *os.Root, parts []string, protected []os.FileInfo) (*os.Root, error) {
	info, err := root.Lstat(".")
	if err != nil {
		return nil, err
	}
	if matchesProtected(info, protected) {
		return nil, errors.New("workspace root aliases a reserved workspace location")
	}
	parent, err := root.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	for _, part := range parts {
		child, info, err := openChildDir(parent, part)
		parent.Close()
		if err != nil {
			return nil, err
		}
		if matchesProtected(info, protected) {
			child.Close()
			return nil, errors.New("parent aliases a reserved workspace location")
		}
		parent = child
	}
	return parent, nil
}

func sameWriteParent(root *os.Root, parts []string, protected []os.FileInfo, original *os.Root) bool {
	parent, err := openWriteParent(root, parts, protected)
	if err != nil {
		return false
	}
	defer parent.Close()
	oldInfo, err := original.Lstat(".")
	if err != nil {
		return false
	}
	newInfo, err := parent.Lstat(".")
	return err == nil && os.SameFile(oldInfo, newInfo)
}

func openWriteTemp(root *os.Root) (string, *os.File, error) {
	for range 4 {
		name := ".flashclaw-write-" + rand.Text()
		f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if !errors.Is(err, fs.ErrExist) {
			return name, f, err
		}
	}
	return "", nil, errors.New("could not allocate a temporary file")
}
