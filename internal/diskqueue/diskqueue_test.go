package diskqueue

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func openTestQueue(t *testing.T, dir string, limit int64, logf AppLogFunc) Interface {
	t.Helper()
	q, err := Open("q", dir, limit, 1, 64, 1, time.Hour, logf)
	require.NoError(t, err)
	t.Cleanup(func() { _ = q.Close() })
	return q
}

func takeFrame(t *testing.T, q Interface, want string) {
	t.Helper()
	select {
	case got := <-q.ReadChan():
		require.Equal(t, []byte(want), got)
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %q", want)
	}
}

func frame(body string) []byte {
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(body))), body...)
}

func requireFileBytes(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestLegacyEncodingAndUnreadOffset(t *testing.T) {
	// Hand-authored expectations from the legacy framing and checkpoint formats.
	expected := map[string][]byte{
		"q.diskqueue.000000.dat": []byte("\x00\x00\x00\x03aaa\x00\x00\x00\x04bbbb"),
		"q.diskqueue.000001.dat": []byte("\x00\x00\x00\x06longer\x00\x00\x00\x01z"),
		"q.diskqueue.meta.dat":   []byte("3\n0,7\n1,15\n"),
	}
	checkUnread := func(t *testing.T, dir string) {
		t.Helper()
		q := openTestQueue(t, dir, 16, nil)
		require.EqualValues(t, 3, q.Depth())
		takeFrame(t, q, "bbbb")
		require.NoError(t, q.Close())
		requireFileBytes(t, filepath.Join(dir, "q.diskqueue.meta.dat"), []byte("2\n1,0\n1,15\n"))

		q = openTestQueue(t, dir, 16, nil)
		require.EqualValues(t, 2, q.Depth())
		takeFrame(t, q, "longer")
		takeFrame(t, q, "z")
		require.Zero(t, q.Depth())
		require.NoError(t, q.Close())
		requireFileBytes(t, filepath.Join(dir, "q.diskqueue.meta.dat"), []byte("0\n1,15\n1,15\n"))
	}
	t.Run("format_specification", func(t *testing.T) {
		dir := t.TempDir()
		for name, data := range expected {
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), data, 0600))
		}
		checkUnread(t, dir)
	})

	modern := t.TempDir()
	q := openTestQueue(t, modern, 16, nil)
	for _, body := range []string{"aaa", "bbbb", "longer", "z"} {
		require.NoError(t, q.Put([]byte(body)))
	}
	takeFrame(t, q, "aaa")
	require.NoError(t, q.Close())
	for name, data := range expected {
		requireFileBytes(t, filepath.Join(modern, name), data)
	}

	t.Run("generated_v1_1_0", func(t *testing.T) {
		fixture := filepath.Join("testdata", "legacy-v1.1.0")
		dir := t.TempDir()
		for name, data := range expected {
			generated, err := os.ReadFile(filepath.Join(fixture, name))
			require.NoError(t, err)
			require.Equal(t, data, generated, name)
			requireFileBytes(t, filepath.Join(modern, name), generated)
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), generated, 0600))
		}
		checkUnread(t, dir)
	})
}

func TestDrainedSegmentRotation(t *testing.T) {
	for _, tc := range []struct {
		name, first string
	}{
		{"exactly_full", "123456789012"},
		{"insufficient_space", "123456789"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, mode := range []string{"same_open", "reopen"} {
				t.Run(mode, func(t *testing.T) {
					dir := t.TempDir()
					var warnings []string
					logf := func(level LogLevel, template string, _ ...any) {
						if level >= WARN {
							warnings = append(warnings, template)
						}
					}
					old := filepath.Join(dir, "q.diskqueue.000000.dat")
					next := filepath.Join(dir, "q.diskqueue.000001.dat")
					q := openTestQueue(t, dir, 16, logf)
					require.NoError(t, q.Put([]byte(tc.first)))
					requireFileBytes(t, old, frame(tc.first))
					require.NoFileExists(t, next)
					takeFrame(t, q, tc.first)
					require.Zero(t, q.Depth())
					if mode == "reopen" {
						require.NoError(t, q.Close())
						q = openTestQueue(t, dir, 16, logf)
					}

					require.NoError(t, q.Put([]byte("next")))
					takeFrame(t, q, "next")
					require.Zero(t, q.Depth())
					require.NoError(t, q.Close())
					requireFileBytes(t, next, frame("next"))
					require.NoFileExists(t, old)
					bad, err := filepath.Glob(old + ".bad*")
					require.NoError(t, err)
					require.Empty(t, bad)
					require.Empty(t, warnings)
				})
			}
		})
	}
}

func TestTruncatedFrameQuarantine(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "q.diskqueue.000000.dat")
	next := filepath.Join(dir, "q.diskqueue.000001.dat")
	meta := filepath.Join(dir, "q.diskqueue.meta.dat")
	truncated := append(frame("ok"), frame("truncated")[:6]...)
	archived := []byte("previously archived segment")
	require.NoError(t, os.WriteFile(old, truncated, 0600))
	require.NoError(t, os.WriteFile(old+".bad", archived, 0600))
	require.NoError(t, os.WriteFile(next, frame("next"), 0600))
	require.NoError(t, os.WriteFile(meta, []byte("3\n0,0\n1,8\n"), 0600))

	var diagnostics []string
	q := openTestQueue(t, dir, 100, func(level LogLevel, template string, _ ...any) {
		if level >= WARN {
			diagnostics = append(diagnostics, template)
		}
	})
	takeFrame(t, q, "ok")
	takeFrame(t, q, "next")
	require.Zero(t, q.Depth())
	require.NoError(t, q.Close())
	require.NoFileExists(t, old)
	requireFileBytes(t, old+".bad", archived)
	requireFileBytes(t, old+".bad.1", truncated)
	require.Equal(t, []string{
		"DISKQUEUE(%s) reading at %d of %s - %s",
		"DISKQUEUE(%s) jump to next file and saving bad file as %s",
	}, diagnostics)

	q = openTestQueue(t, dir, 100, nil)
	require.Zero(t, q.Depth())
	require.NoError(t, q.Close())
}

func TestInvalidMetadataOpenPreservesFiles(t *testing.T) {
	for name, metadata := range map[string]string{
		"invalid_integer":  "1\n0,0\n0,invalid\n",
		"overflow":         "1\n0,0\n0,9223372036854775808\n",
		"offset_past_file": "1\n0,9\n0,9\n",
		"reversed_cursors": "1\n0,7\n0,6\n",
		"trailing_data":    "1\n0,0\n0,8\ntrailing",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			segment := filepath.Join(dir, "q.diskqueue.000000.dat")
			meta := filepath.Join(dir, "q.diskqueue.meta.dat")
			require.NoError(t, os.WriteFile(segment, frame("data"), 0600))
			require.NoError(t, os.WriteFile(meta, []byte(metadata), 0600))

			q, err := Open("q", dir, 16, 1, 64, 1, time.Hour, nil)
			require.Error(t, err)
			require.Nil(t, q)
			requireFileBytes(t, meta, []byte(metadata))
			requireFileBytes(t, segment, frame("data"))
		})
	}
}

func TestUnverifiableCheckpointCursorsPreserveFiles(t *testing.T) {
	for _, tc := range []struct {
		name, metadata, wantError string
		newer, truncated          bool
	}{
		{"read_inside_frame", "1\n0,1\n0,8\n", "invalid checkpoint read cursor: cannot reach frame boundary", false, false},
		{"write_inside_frame", "1\n0,0\n0,7\n", "invalid checkpoint write cursor: cannot reach frame boundary", false, false},
		{"write_inside_frame_after_valid_read", "1\n0,8\n0,15\n", "invalid checkpoint write cursor: cannot reach frame boundary", false, false},
		{"write_inside_frame_with_newer_segment", "1\n0,0\n0,7\n", "invalid checkpoint write cursor: cannot reach frame boundary", true, false},
		{"read_beyond_eof", "0\n0,17\n0,17\n", "invalid checkpoint read cursor: offset 17 is beyond EOF", false, false},
		{"write_beyond_eof_with_newer_segment", "2\n0,8\n0,17\n", "invalid checkpoint write cursor: offset 17 is beyond EOF", true, false},
		{"truncated_active_tail", "1\n0,8\n0,16\n", "invalid checkpoint write cursor: offset 16 is beyond EOF", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			segment := append(frame("seen"), frame("next")...)
			if tc.truncated {
				segment = segment[:len(segment)-2]
			}
			files := map[string][]byte{
				"q.diskqueue.meta.dat":       []byte(tc.metadata),
				"q.diskqueue.000000.dat":     segment,
				"q.diskqueue.000000.dat.bad": []byte("existing archive"),
			}
			if tc.newer {
				files["q.diskqueue.000001.dat"] = frame("more")
			}
			for name, body := range files {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), body, 0600))
			}

			q, err := Open("q", dir, 16, 1, 64, 1, time.Hour, nil)
			if q != nil {
				t.Cleanup(func() { require.NoError(t, q.Close()) })
			}
			require.ErrorContains(t, err, tc.wantError)
			require.Nil(t, q)
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Len(t, entries, len(files))
			for name, body := range files {
				requireFileBytes(t, filepath.Join(dir, name), body)
			}
		})
	}
}

func TestStaleWriteCheckpointAtFrameBoundary(t *testing.T) {
	for _, mode := range []string{"longer_tail", "newer_segment"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			old := filepath.Join(dir, "q.diskqueue.000000.dat")
			meta := filepath.Join(dir, "q.diskqueue.meta.dat")
			rows := append(frame("seen"), frame("left")...)
			rows = append(rows, frame("tail")...)
			require.NoError(t, os.WriteFile(old, rows, 0600))
			require.NoError(t, os.WriteFile(meta, []byte("1\n0,8\n0,16\n"), 0600))
			want := []string{"left", "tail"}
			if mode == "newer_segment" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "q.diskqueue.000001.dat"), frame("more"), 0600))
				want = append(want, "more")
			}

			q := openTestQueue(t, dir, 16, nil)
			require.EqualValues(t, len(want), q.Depth())
			for _, body := range want {
				takeFrame(t, q, body)
			}
			require.Zero(t, q.Depth())
			require.NoError(t, q.Close())
			bad, err := filepath.Glob(filepath.Join(dir, "*.bad*"))
			require.NoError(t, err)
			require.Empty(t, bad)
		})
	}
}
