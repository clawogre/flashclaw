package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"flashclaw/internal/config"
	"flashclaw/internal/model"
	"flashclaw/internal/workspace"
)

func copilotSession(id string, provider config.Provider, layout workspace.Layout) (*model.CopilotSession, error) {
	if provider.Backend != "github-copilot" {
		return nil, errors.New("login requires a configured github-copilot provider ID")
	}
	if provider.BaseURL != "" || provider.APIKey != "" || provider.AccessKeyID != "" ||
		provider.SecretAccessKey != "" || len(provider.Models) != 0 {
		return nil, errors.New("github-copilot requires device login and uses the account's live endpoints and models")
	}
	data := layout.DataDir
	if data == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return nil, errors.New("GitHub Copilot requires --data-dir or a user config directory")
		}
		work, err := filepath.Abs(layout.WorkDir)
		if err != nil {
			return nil, errors.New("resolve GitHub Copilot workspace")
		}
		data = filepath.Join(dir, "flashclaw", "workspaces", fmt.Sprintf("%x", sha256.Sum256([]byte(work))))
	}
	// A provider ID is a config key and need not be a safe path component.
	state := filepath.Join(data, "credentials", "github-copilot", fmt.Sprintf("%x", sha256.Sum256([]byte(id))))
	return model.NewCopilotSession(state), nil
}
