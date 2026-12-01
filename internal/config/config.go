// Package config loads the operator-supplied FlashClaw settings.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"

	"go.yaml.in/yaml/v3"
)

const (
	DefaultPath = "flashclaw.yaml"
	maxFileSize = 64 << 10
)

type Config struct {
	Telegram     Telegram `yaml:"telegram"`
	Model        Model    `yaml:"model"`
	SummaryModel *Model   `yaml:"summary_model"`
	Memory       Memory   `yaml:"memory"`
	Storage      Storage  `yaml:"storage"`
	Codex        Codex    `yaml:"codex"`
	Tracing      Tracing  `yaml:"tracing"`
}

type Telegram struct {
	Token         string     `yaml:"token"`
	ChatID        int64      `yaml:"chat_id"`
	UserID        int64      `yaml:"user_id"`
	GroupChatIDs  chatIDList `yaml:"group_chat_ids"`
	VisionChatIDs chatIDList `yaml:"vision_chat_ids"`
}

type chatIDList []int64

func (ids *chatIDList) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.SequenceNode {
		return errors.New("chat IDs must be a list")
	}
	decoded := make(chatIDList, 0, len(node.Content))
	for _, entry := range node.Content {
		if entry.Kind == yaml.AliasNode {
			entry = entry.Alias
		}
		// The YAML decoder can coerce floats to integers and skip null entries.
		if entry.Kind != yaml.ScalarNode || entry.ShortTag() != "!!int" {
			return errors.New("chat IDs must be integers")
		}
		var id int64
		if err := entry.Decode(&id); err != nil {
			return err
		}
		decoded = append(decoded, id)
	}
	*ids = decoded
	return nil
}

func (t Telegram) validateChatIDs() error {
	seen := map[int64]struct{}{t.ChatID: {}}
	for i, id := range t.GroupChatIDs {
		if id >= 0 {
			return fmt.Errorf("telegram.group_chat_ids entry %d must be a negative Telegram chat ID", i+1)
		}
		if _, duplicate := seen[id]; duplicate {
			return fmt.Errorf("telegram.group_chat_ids entry %d duplicates an allowed chat ID", i+1)
		}
		seen[id] = struct{}{}
	}
	vision := make(map[int64]bool, len(t.VisionChatIDs))
	for i, id := range t.VisionChatIDs {
		if _, allowed := seen[id]; id == 0 || !allowed {
			return fmt.Errorf("telegram.vision_chat_ids entry %d must be an allowed Telegram chat ID", i+1)
		}
		if vision[id] {
			return fmt.Errorf("telegram.vision_chat_ids entry %d duplicates a vision chat ID", i+1)
		}
		vision[id] = true
	}
	return nil
}

type Model struct {
	Backend         string `yaml:"backend"`
	Name            string `yaml:"name"`
	BaseURL         string `yaml:"base_url"`
	APIKey          string `yaml:"api_key"`
	ReasoningEffort string `yaml:"reasoning_effort"`
}

type Memory struct {
	Enabled bool `yaml:"enabled"`
}

type Storage struct {
	DBPath string `yaml:"db_path"`
}

type Codex struct {
	StateDir string `yaml:"state_dir"`
}

type Tracing struct {
	CaptureContent bool   `yaml:"capture_content"`
	Endpoint       string `yaml:"endpoint"`
	PublicKey      string `yaml:"public_key"`
	SecretKey      string `yaml:"secret_key"`
	ArchiveDir     string `yaml:"archive_dir"`
}

// Load reads one YAML document. Required fields depend on the selected command
// and backend; callers validate those before opening any state or network connection.
func Load(path string) (Config, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return Config{}, errors.New("configuration file not found: create flashclaw.yaml in the workspace")
	}
	if err != nil {
		return Config{}, errors.New("cannot access configuration file")
	}
	if !info.Mode().IsRegular() {
		return Config{}, errors.New("configuration file must be a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return Config{}, errors.New("cannot open configuration file")
	}
	defer f.Close()
	info, err = f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return Config{}, errors.New("cannot validate configuration file")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil {
		return Config{}, errors.New("cannot read configuration file")
	}
	if len(data) > maxFileSize {
		return Config{}, errors.New("configuration file exceeds 64 KiB")
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	cfg := &Config{Memory: Memory{Enabled: true}}
	if err := decoder.Decode(&cfg); errors.Is(err, io.EOF) || (err == nil && cfg == nil) {
		return Config{}, errors.New("configuration file must contain a YAML mapping")
	} else if err != nil {
		// Parser errors can include raw scalar values or misspelled keys that
		// contain secrets. Never attach an underlying parser error to a log.
		return Config{}, errors.New("invalid YAML configuration: check syntax, field names, duplicates and value types")
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return Config{}, errors.New("configuration file must contain exactly one YAML document")
	}
	if err := cfg.Telegram.validateChatIDs(); err != nil {
		return Config{}, err
	}
	summaryKey := cfg.SummaryModel != nil && cfg.SummaryModel.APIKey != ""
	if (summaryKey || cfg.Telegram.Token != "" || cfg.Model.APIKey != "" || cfg.Tracing.PublicKey != "" || cfg.Tracing.SecretKey != "") && info.Mode().Perm() != 0600 {
		return Config{}, errors.New("configuration file with credentials must have mode 0600 (chmod 600)")
	}
	return *cfg, nil
}
