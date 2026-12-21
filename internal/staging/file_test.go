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
	t.Run("group-only final mode", func(t *testing.T) {
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		require.NoError(t, err)
		defer root.Close()
		require.NoError(t, root.WriteFile("final", []byte("before"), 0600))
		f, err := Create()
		require.NoError(t, err)
		defer os.Remove(f.Name())
		_, err = f.WriteString("after")
		require.NoError(t, err)
		require.NoError(t, f.Close())
		pin, err := Publish(f.Name(), root, "final", 0060, true)
		require.NoError(t, err)
		defer pin.Close()
		fi, err := root.Stat("final")
		require.NoError(t, err)
		require.Equal(t, fs.FileMode(0060), fi.Mode().Perm())
		buf := make([]byte, 5)
		_, err = pin.ReadAt(buf, 0)
		require.NoError(t, err)
		require.Equal(t, "after", string(buf))
	})
	t.Run("setgid destination", func(t *testing.T) {
		groups, err := os.Getgroups()
		require.NoError(t, err)
		if os.Geteuid() == 0 {
			groups = append(groups, 65534)
		}
		f, err := Create()
		require.NoError(t, err)
		defer os.Remove(f.Name())
		source, err := f.Stat()
		require.NoError(t, err)
		require.NoError(t, f.Close())
		for _, gid := range groups {
			if gid == int(source.Sys().(*syscall.Stat_t).Gid) {
				continue
			}
			dir := t.TempDir()
			require.NoError(t, os.Chown(dir, -1, gid))
			require.NoError(t, os.Chmod(dir, os.ModeSetgid|0770))
			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			defer root.Close()
			require.NoError(t, root.WriteFile("final", []byte("before"), 0660))
			pin, err := Publish(f.Name(), root, "final", 0660, true)
			require.NoError(t, err)
			defer pin.Close()
			st, err := root.Stat("final")
			require.NoError(t, err)
			require.Equal(t, gid, int(st.Sys().(*syscall.Stat_t).Gid))
			require.Equal(t, fs.FileMode(0660), st.Mode().Perm())
			return
		}
		t.Skip("requires a second group for the setgid directory")
	})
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
				source, err := f.Stat()
				require.NoError(t, err)
				require.NoError(t, f.Close())
				if replace {
					_, err = Publish(f.Name(), root, "final", 0640, false)
					require.ErrorIs(t, err, fs.ErrExist)
				}
				published, err := Publish(f.Name(), root, "final", 0640, replace)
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
