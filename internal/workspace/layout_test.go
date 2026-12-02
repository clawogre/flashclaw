package workspace

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveLayout(t *testing.T) {
	root := t.TempDir()
	work, data := filepath.Join(root, "workspace"), filepath.Join(root, "data")
	for _, dir := range []string{work, data, filepath.Join(work, "nested"), filepath.Join(data, "nested")} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "data-link")
	if err := os.Symlink(data, link); err != nil {
		t.Fatal(err)
	}
	if layout, err := ResolveLayout(work, data); err != nil || layout.ConfigPath("flashclaw.yaml") != filepath.Join(data, "flashclaw.yaml") {
		t.Fatalf("split layout = %+v, %v", layout, err)
	}
	if layout, err := ResolveLayout(work, ""); err != nil || layout.ConfigPath("flashclaw.yaml") != filepath.Join(work, "flashclaw.yaml") {
		t.Fatalf("legacy layout = %+v, %v", layout, err)
	}
	for _, tc := range [][2]string{{work, work}, {work, filepath.Join(work, "nested")}, {filepath.Join(data, "nested"), data}, {work, link}, {work, filepath.Join(root, "missing")}} {
		if _, err := ResolveLayout(tc[0], tc[1]); err == nil {
			t.Fatalf("accepted invalid layout %q", tc)
		}
	}
	if err := os.Chmod(data, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveLayout(work, data); err == nil {
		t.Fatal("accepted non-private runtime state")
	}
}
