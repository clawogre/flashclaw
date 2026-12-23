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
	dataDir, err := filepath.Abs(data)
	if err != nil {
		return Layout{}, fmt.Errorf("resolve --data-dir: %w", err)
	}
	info, err := os.Lstat(dataDir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return Layout{}, errors.New("--data-dir must be an existing private directory (mode 0700), not a symlink")
	}
	realData, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return Layout{}, fmt.Errorf("resolve private data directory: %w", err)
	}
	workDir, err := filepath.Abs(workspace)
	if err != nil {
		return Layout{}, fmt.Errorf("resolve --workspace: %w", err)
	}
	realWork, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		return Layout{}, fmt.Errorf("resolve workspace directory: %w", err)
	}
	// Compare the physical directories so aliases cannot hide overlap, but
	// retain the configured names for prompts, shell cwd and tool paths.
	if containsPath(realWork, realData) || containsPath(realData, realWork) {
		return Layout{}, errors.New("--data-dir and --workspace must be separate directories, neither inside the other")
	}
	return Layout{WorkDir: workDir, DataDir: dataDir}, nil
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
