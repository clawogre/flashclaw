package main

import (
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
)

// The release build sets version from the Git tag with -ldflags -X.
var version = "dev"

func buildCommit() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" && setting.Value != "" {
				return setting.Value
			}
		}
	}
	return "unknown"
}

// Only advertise the package snapshot when it matches this running binary.
func installedSourceInstructions(dir, commit string) string {
	if commit == "unknown" || commit == "" {
		return ""
	}
	if marker, err := os.ReadFile(filepath.Join(dir, "source.commit")); err != nil || strings.TrimSpace(string(marker)) != commit {
		return ""
	}
	source := filepath.Join(dir, "source")
	if info, err := os.Stat(source); err != nil || !info.IsDir() {
		return ""
	}
	return "\n\nThe source snapshot for this running FlashClaw build is at " + source + "/. Read files there on demand when investigating FlashClaw itself; this is package-managed, not your workspace."
}
