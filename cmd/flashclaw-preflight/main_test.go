package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/config"
)

func TestPreflightConfig(t *testing.T) {
	const pid = "42"
	procRoot := t.TempDir()
	proc := filepath.Join(procRoot, pid)
	cwd := t.TempDir()
	require.NoError(t, os.Mkdir(proc, 0700))
	require.NoError(t, os.Symlink(cwd, filepath.Join(proc, "cwd")))
	cmdline := filepath.Join(proc, "cmdline")
	defaultYAML := filepath.Join(config.DefaultDataDir, config.DefaultPath)

	stopped, err := configPath(procRoot, "0")
	require.NoError(t, err)
	require.Equal(t, defaultYAML, stopped)

	// A workspace flag must not change where the service's config is read.
	const argv0 = "/usr/bin/flashclaw\x00--workspace\x00elsewhere\x00"
	require.NoError(t, os.WriteFile(cmdline, []byte(argv0), 0600))
	running, err := configPath(procRoot, pid)
	require.NoError(t, err)
	require.Equal(t, defaultYAML, running)

	for _, dir := range []string{"relative-data", filepath.Join(cwd, "absolute-data")} {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			require.NoError(t, os.WriteFile(cmdline, []byte(argv0+"--data-dir\x00"+dir+"\x00"), 0600))
			data := dir
			if !filepath.IsAbs(data) {
				data = filepath.Join(cwd, data)
			}
			yaml := filepath.Join(data, config.DefaultPath)
			got, err := configPath(procRoot, pid)
			require.NoError(t, err)
			require.Equal(t, yaml, got)

			require.NoError(t, os.Mkdir(data, 0700))
			const valid = "openviking: {base_url: http://127.0.0.1:1, api_key: fixture}\n"
			require.NoError(t, os.WriteFile(yaml, []byte(valid), 0600))
			require.NoError(t, check(procRoot, pid))
			require.NoError(t, os.WriteFile(yaml, []byte(valid+"model: {backend: legacy}\n"), 0600))
			require.ErrorContains(t, check(procRoot, pid), "old model configuration")
		})
	}
}
