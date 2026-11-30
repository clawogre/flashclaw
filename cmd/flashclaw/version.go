package main

import "runtime/debug"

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
