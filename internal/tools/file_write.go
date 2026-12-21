package tools

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"flashclaw/internal/generatedid"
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

func writeFile(workspace, dataDir string, a WriteArgs) (any, error) {
	path, err := workspaceFilePath(workspace, a.Path)
	if err != nil {
		return nil, fmt.Errorf("resolve write path: %w", err)
	}
	pos := position{a.StartLine, a.StartChar, a.StartText}
	if err := pos.validate(); err != nil {
		return nil, fmt.Errorf("validate write position: %w", err)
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

	target, err := resolveWriteTarget(path, a.Create)
	if err != nil {
		return nil, fmt.Errorf("resolve write target: %w", err)
	}
	parent, err := openWriteParent(target.dir, dataDir, a.Create)
	if err != nil {
		return nil, fmt.Errorf("open write directory: %w", err)
	}
	defer func() { _ = parent.Close() }()

	var priorDigest [sha256.Size]byte
	next := *a.Content
	mode := os.FileMode(0600)
	if a.Create {
		if _, err := parent.Lstat(target.name); !errors.Is(err, fs.ErrNotExist) {
			if err != nil {
				return nil, fmt.Errorf("inspect create target: %w", err)
			}
			return nil, errors.New("write conflict: create requires a missing file")
		}
	} else {
		prior, info, err := readRootedText(parent, target.name, os.O_RDWR)
		if err != nil {
			return nil, fmt.Errorf("open and read write target: %w", err)
		}
		if !os.SameFile(target.info, info) || target.info.Mode() != info.Mode() {
			return nil, errors.New("write conflict: file changed while opening it; read it again")
		}
		priorDigest = sha256.Sum256(prior)
		if versionToken(priorDigest) != *a.ExpectedVersion {
			return nil, errors.New("write conflict: expected_version does not match the current file; read it again")
		}
		mode = info.Mode().Perm()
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
		return nil, fmt.Errorf("create temporary write file: %w", err)
	}
	defer func() { _ = parent.Remove(tmpName) }()
	defer func() { _ = tmp.Close() }()
	if _, err := io.WriteString(tmp, next); err != nil {
		return nil, fmt.Errorf("write temporary file: %w", err)
	}
	if err := tmp.Chmod(mode); err != nil {
		return nil, fmt.Errorf("set temporary file permissions: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return nil, fmt.Errorf("sync temporary file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, fmt.Errorf("close temporary file: %w", err)
	}

	// Registry serializes its own writes. These checks catch observable changes
	// by other processes, but a portable filesystem rename is not an external CAS.
	if !a.Create {
		current, info, err := readRootedText(parent, target.name, os.O_RDWR)
		if err != nil {
			return nil, fmt.Errorf("write conflict: recheck file before replacement: %w", err)
		}
		if !os.SameFile(target.info, info) || target.info.Mode() != info.Mode() || sha256.Sum256(current) != priorDigest {
			return nil, errors.New("write conflict: file changed before replacement; read it again")
		}
	}
	if err := target.recheck(path, parent); err != nil {
		return nil, fmt.Errorf("write conflict: %w", err)
	}
	if a.Create {
		// Link installs the already-written file without ever replacing an entry
		// another process may have created since Lstat.
		if err := parent.Link(tmpName, target.name); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return nil, fmt.Errorf("write conflict: path is no longer missing: %w", err)
			}
			return nil, fmt.Errorf("install new file: %w", err)
		}
	} else if err := parent.Rename(tmpName, target.name); err != nil {
		return nil, fmt.Errorf("replace file: %w", err)
	}
	return writeResult{Version: versionToken(sha256.Sum256([]byte(next))), Created: a.Create}, nil
}

// Only creates beneath the initialized data root may fill in missing parents.
func openWriteParent(dir, dataDir string, create bool) (*os.Root, error) {
	if !create || dataDir == "" {
		return os.OpenRoot(dir)
	}
	base, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, err
	}
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(base, absolute)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return os.OpenRoot(dir)
	}
	// Do not normalize away components whose on-disk meaning may differ.
	for component := range strings.SplitSeq(filepath.ToSlash(dir), "/") {
		if component == ".." {
			return nil, errors.New("data directory create path must not contain parent traversal")
		}
	}
	root, err := os.OpenRoot(base)
	if err != nil || rel == "." {
		return root, err
	}
	for name := range strings.SplitSeq(filepath.ToSlash(rel), "/") {
		if err := root.Mkdir(name, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
			_ = root.Close()
			return nil, err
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

type writeTarget struct {
	dir, name string
	info      os.FileInfo
}

func resolveWriteTarget(path string, create bool) (writeTarget, error) {
	var target writeTarget
	if !create {
		// Stat checks the original path before EvalSymlinks normalizes it.
		info, err := os.Stat(path)
		if err != nil {
			return writeTarget{}, fmt.Errorf("stat existing target: %w", err)
		}
		if err := checkReadable(info); err != nil {
			return writeTarget{}, fmt.Errorf("validate existing target: %w", err)
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return writeTarget{}, fmt.Errorf("resolve target links: %w", err)
		}
		path, target.info = resolved, info
	}
	target.dir, target.name = filepath.Split(path)
	if target.name == "" || target.name == "." || target.name == ".." {
		return writeTarget{}, errors.New("path must identify a file")
	}
	if target.dir == "" {
		target.dir = "."
	}
	return target, nil
}

func (t writeTarget) recheck(path string, parent *os.Root) error {
	current, err := resolveWriteTarget(path, t.info == nil)
	if err != nil {
		return fmt.Errorf("resolve destination again: %w", err)
	}
	if current.name != t.name || (t.info != nil && (!os.SameFile(t.info, current.info) || t.info.Mode() != current.info.Mode())) {
		return errors.New("destination changed; read it again")
	}
	openedParent, err := parent.Stat(".")
	if err != nil {
		return fmt.Errorf("stat opened directory: %w", err)
	}
	currentParent, err := os.Stat(current.dir)
	if err != nil {
		return fmt.Errorf("stat resolved directory: %w", err)
	}
	if !os.SameFile(openedParent, currentParent) {
		return errors.New("parent directory changed")
	}
	return nil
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

func openWriteTemp(root *os.Root) (string, *os.File, error) {
	for range 4 {
		name := generatedid.New(generatedid.TempFile)
		f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if !errors.Is(err, fs.ErrExist) {
			return name, f, err
		}
	}
	return "", nil, errors.New("could not allocate a temporary file")
}
