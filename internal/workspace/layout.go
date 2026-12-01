package workspace

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Layout keeps user-authored files separate from private runtime state when an
// operator opts in. An empty DataDir denotes the historical layout.
type Layout struct {
	WorkDir string
	DataDir string
}

func ResolveLayout(workspace, data string) (Layout, error) {
	if data == "" {
		return Layout{WorkDir: workspace}, nil
	}
	abs, err := filepath.Abs(data)
	if err != nil {
		return Layout{}, fmt.Errorf("resolve --data-dir: %w", err)
	}
	info, err := os.Lstat(abs)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return Layout{}, errors.New("--data-dir must be an existing private directory (mode 0700), not a symlink")
	}
	data, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return Layout{}, fmt.Errorf("resolve private data directory: %w", err)
	}
	work, err := filepath.Abs(workspace)
	if err != nil {
		return Layout{}, fmt.Errorf("resolve --workspace: %w", err)
	}
	work, err = filepath.EvalSymlinks(work)
	if err != nil {
		return Layout{}, fmt.Errorf("resolve workspace directory: %w", err)
	}
	if containsPath(work, data) || containsPath(data, work) {
		return Layout{}, errors.New("--data-dir and --workspace must be separate directories, neither inside the other")
	}
	return Layout{WorkDir: work, DataDir: data}, nil
}

func containsPath(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (l Layout) ConfigPath(name string) string {
	if l.DataDir != "" {
		return filepath.Join(l.DataDir, name)
	}
	return filepath.Join(l.WorkDir, name)
}

// DataInstructions tell skills where to put their runtime data; skill code is
// still discovered and loaded exclusively from workspace/skills.
func (l Layout) DataInstructions() string {
	if l.DataDir == "" {
		return ""
	}
	return fmt.Sprintf("\n\nThe private data directory is %q. For a skill's runtime state, cache or temporary files, use its own subdirectory under %q. Keep skill code and definitions under workspace/skills/.", l.DataDir, filepath.Join(l.DataDir, "skills"))
}
