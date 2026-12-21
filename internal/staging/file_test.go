package staging

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/generatedid"
)

func TestPublish(t *testing.T) {
	base := t.TempDir()
	t.Setenv("TMPDIR", base)
	for _, cross := range []bool{false, true} {
		label := "same mount"
		if cross {
			label = "different mount"
		}
		t.Run(label, func(t *testing.T) {
			directory := t.TempDir()
			if cross {
				a, err := os.Stat(base)
				require.NoError(t, err)
				b, err := os.Stat("/dev/shm")
				if err != nil || a.Sys().(*syscall.Stat_t).Dev == b.Sys().(*syscall.Stat_t).Dev {
					t.Skip("no separate tmpfs")
				}
				directory, err = os.MkdirTemp("/dev/shm", "flashclaw-test-")
				if err != nil {
					t.Skipf("no writable tmpfs: %v", err)
				}
				t.Cleanup(func() { require.NoError(t, os.RemoveAll(directory)) })
			}
			root, err := os.OpenRoot(directory)
			require.NoError(t, err)
			defer root.Close()
			for _, replace := range []bool{false, true} {
				f, err := Create()
				require.NoError(t, err)
				defer os.Remove(f.Name())
				require.Equal(t, filepath.Join(base, "flashclaw"), filepath.Dir(f.Name()))
				require.True(t, generatedid.Valid(generatedid.TempFile, filepath.Base(f.Name())))
				text := "first"
				if replace {
					text = "replacement"
				}
				_, err = f.WriteString(text)
				require.NoError(t, err)
				require.NoError(t, f.Chmod(0640))
				source, err := f.Stat()
				require.NoError(t, err)
				require.NoError(t, f.Close())
				if replace {
					_, err = Publish(f.Name(), root, "final", false)
					require.ErrorIs(t, err, fs.ErrExist)
				}
				published, err := Publish(f.Name(), root, "final", replace)
				require.NoError(t, err)
				defer published.Close()
				pinned, err := published.Stat()
				require.NoError(t, err)
				actual, err := root.Stat("final")
				require.NoError(t, err)
				require.True(t, os.SameFile(pinned, actual))
				require.Equal(t, !cross, os.SameFile(source, actual))
				require.Equal(t, fs.FileMode(0640), actual.Mode().Perm())
				contents, err := root.ReadFile("final")
				require.NoError(t, err)
				require.Equal(t, text, string(contents))
				entries, err := os.ReadDir(directory)
				require.NoError(t, err)
				require.Len(t, entries, 1)
			}
		})
	}
}
