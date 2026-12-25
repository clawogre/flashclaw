// Package config loads the operator-supplied FlashClaw settings.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	"go.yaml.in/yaml/v3"

	"flashclaw/internal/texttokens"
)

const (
	DefaultPath = "flashclaw.yaml"
	maxFileSize = 64 << 10
)

type Config struct {
	ReasoningEfforts map[string][]string `yaml:"reasoning_efforts"`
	ChatTokenBudget  int64               `yaml:"chat_token_budget"`
	Providers        map[string]Provider `yaml:"providers"`
	Telegram         Telegram            `yaml:"telegram"`
	Feishu           *Feishu             `yaml:"feishu"`
	Model            Model               `yaml:"model"`
	SummaryModel     *Model              `yaml:"summary_model"`
	MemoryModel      *Model              `yaml:"memory_model"`
	OpenViking       OpenViking          `yaml:"openviking"`
	Storage          Storage             `yaml:"storage"`
	Codex            Codex               `yaml:"codex"`
	Tracing          Tracing             `yaml:"tracing"`
}

type Telegram struct {
	Token        string       `yaml:"token"`
	ChatID       int64        `yaml:"chat_id"`
	UserID       int64        `yaml:"user_id"`
	GroupChatIDs groupChatIDs `yaml:"group_chat_ids"`
}

type groupChatIDs []int64

func (ids *groupChatIDs) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.SequenceNode {
		return &yamlValueError{node.Line, node.Column, "telegram.group_chat_ids must be a list"}
	}
	decoded := make(groupChatIDs, 0, len(node.Content))
	for _, entry := range node.Content {
		line, column := entry.Line, entry.Column
		if entry.Kind == yaml.AliasNode {
			entry = entry.Alias
		}
		// The YAML decoder can coerce floats to integers and skip null entries.
		if entry.Kind != yaml.ScalarNode || entry.ShortTag() != "!!int" {
			return &yamlValueError{line, column, "telegram.group_chat_ids entries must be integers"}
		}
		var id int64
		if err := entry.Decode(&id); err != nil {
			return &yamlValueError{line, column, "telegram.group_chat_ids entry must be an integer within range"}
		}
		decoded = append(decoded, id)
	}
	*ids = decoded
	return nil
}

func (t Telegram) validateGroupChatIDs() error {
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
	return nil
}

type Provider struct {
	AccessKeyID     string   `yaml:"access_key_id"`
	SecretAccessKey string   `yaml:"secret_access_key"`
	Backend         string   `yaml:"backend"`
	BaseURL         string   `yaml:"base_url"`
	APIKey          string   `yaml:"api_key"`
	Models          []string `yaml:"models"`
}

func SplitModelRef(ref string) (provider, name string, ok bool) {
	provider, name, ok = strings.Cut(ref, "/")
	return provider, name, ok && provider != "" && name != "" &&
		strings.TrimSpace(provider) == provider && strings.TrimSpace(name) == name
}

type Model struct {
	Ref                     string    `yaml:"ref"`
	ReasoningEffort         string    `yaml:"reasoning_effort"`
	ImageRequestMaxBytes    byteLimit `yaml:"image_request_max_bytes"`
	ImageRequestTokenBudget yaml.Node `yaml:"image_request_token_budget"`
	ImageTokensPerImage     yaml.Node `yaml:"image_tokens_per_image"`
}

// ImageTokenFallback validates the configured integer without YAML coercion.
func (m Model) ImageTokenFallback() (int, error) {
	var n int
	if !decodeImageBudgetInt(&m.ImageTokensPerImage, &n) || n < 0 {
		return 0, errors.New("image_tokens_per_image must be a nonnegative integer within range")
	}
	return n, nil
}

// ImageInputBudget returns an optional override for native-image chat requests.
func (m Model) ImageInputBudget() (int64, error) {
	var n int64
	if !decodeImageBudgetInt(&m.ImageRequestTokenBudget, &n) || n < 0 {
		return 0, errors.New("image_request_token_budget must be a nonnegative integer within range")
	}
	return n, nil
}

func decodeImageBudgetInt(node *yaml.Node, dst any) bool {
	if node.Kind == 0 {
		return true
	}
	if node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	return node != nil && node.Kind == yaml.ScalarNode && node.ShortTag() == "!!int" && node.Decode(dst) == nil
}

// byteLimit rejects YAML scalar coercions such as fractional values.
type byteLimit int

func (limit *byteLimit) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode || node.ShortTag() != "!!int" {
		return &yamlValueError{node.Line, node.Column, "image_request_max_bytes must be an integer"}
	}
	var n int
	if err := node.Decode(&n); err != nil {
		return &yamlValueError{node.Line, node.Column, "image_request_max_bytes must be an integer within range"}
	}
	*limit = byteLimit(n)
	return nil
}

type OpenViking struct {
	BaseURL string `yaml:"base_url"`
	APIKey  string `yaml:"api_key"`
}

func (v OpenViking) Validate() error {
	u, e := url.Parse(v.BaseURL)
	if e != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return errors.New("openviking.base_url must be an absolute HTTP(S) service URL")
	}
	if v.APIKey == "" || strings.TrimSpace(v.APIKey) != v.APIKey || strings.IndexFunc(v.APIKey, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
		return errors.New("openviking.api_key must be a non-empty single line")
	}
	return nil
}

type Storage struct {
	DBPath string `yaml:"db_path"`
}

type Codex struct {
	StateDir string `yaml:"state_dir"`
}

type Tracing struct {
	Headers          map[string]string `yaml:"headers"`
	CaptureContent   bool              `yaml:"capture_content"`
	Outputs          []string          `yaml:"outputs"`
	CaptureRawBodies bool              `yaml:"capture_raw_bodies"`
	Endpoint         string            `yaml:"endpoint"`
	PublicKey        string            `yaml:"public_key"`
	SecretKey        string            `yaml:"secret_key"`
}

// Load reads one YAML document. Required fields depend on the selected command
// and backend; callers validate those before opening any state or network connection.
func Load(path string) (Config, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return Config{}, fmt.Errorf("configuration file not found: create %q", path)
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
	// Decode only keys for the migration diagnostic, then apply strict decoding.
	var sections map[string]yaml.Node
	if yaml.Unmarshal(data, &sections) == nil {
		if budget, ok := sections["chat_token_budget"]; ok {
			value := &budget
			if value.Kind == yaml.AliasNode {
				value = value.Alias
			}
			var n int64
			if value == nil || value.Kind != yaml.ScalarNode || value.ShortTag() != "!!int" || value.Decode(&n) != nil {
				return Config{}, explainYAMLError(path, yamlValueAt(budget, "chat_token_budget must be a positive integer within range"))
			}
		}
		for _, field := range []string{"model", "summary_model"} {
			section := sections[field]
			var keys map[string]yaml.Node
			if section.Kind != 0 && section.Decode(&keys) == nil {
				for _, legacy := range []string{"backend", "name", "base_url", "api_key"} {
					if _, found := keys[legacy]; found {
						return Config{}, fmt.Errorf("%s uses the old model configuration: migrate flashclaw.yaml manually using docs/model-provider-migration.md", field)
					}
				}
			}
		}
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	cfg := &Config{ChatTokenBudget: texttokens.DefaultChatBudget}
	if err := decoder.Decode(&cfg); errors.Is(err, io.EOF) || (err == nil && cfg == nil) {
		return Config{}, fmt.Errorf("configuration file %q must contain a YAML mapping", path)
	} else if err != nil {
		return Config{}, explainYAMLError(path, err)
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return Config{}, explainYAMLError(path, err)
		}
		return Config{}, fmt.Errorf("configuration file %q must contain exactly one YAML document (second document at line %d)", path, extra.Line)
	}
	if cfg.ChatTokenBudget <= 0 {
		return Config{}, explainYAMLError(path, yamlValueAt(sections["chat_token_budget"], "chat_token_budget must be positive"))
	}
	if err := cfg.Telegram.validateGroupChatIDs(); err != nil {
		return Config{}, err
	}
	if cfg.Feishu != nil {
		if err := cfg.Feishu.Validate(); err != nil {
			return Config{}, err
		}
	}
	for _, section := range []struct {
		name  string
		model *Model
	}{{"model", &cfg.Model}, {"summary_model", cfg.SummaryModel}, {"memory_model", cfg.MemoryModel}} {
		if section.model == nil {
			continue
		}
		if section.model.ImageRequestMaxBytes < 0 {
			node := sections[section.name]
			var fields map[string]yaml.Node
			// The typed decode already rejected invalid YAML. This lookup is
			// only for diagnostics; a missing position does not hide the error.
			if node.Decode(&fields) != nil {
				fields = nil
			}
			return Config{}, explainYAMLError(path, yamlValueAt(fields["image_request_max_bytes"], section.name+".image_request_max_bytes must be nonnegative"))
		}
		if _, err := section.model.ImageTokenFallback(); err != nil {
			return Config{}, explainYAMLError(path, yamlValueAt(section.model.ImageTokensPerImage, section.name+"."+err.Error()))
		}
		if _, err := section.model.ImageInputBudget(); err != nil {
			return Config{}, explainYAMLError(path, yamlValueAt(section.model.ImageRequestTokenBudget, section.name+"."+err.Error()))
		}
	}
	hasProviderKey := false
	for _, provider := range cfg.Providers {
		hasProviderKey = hasProviderKey || provider.APIKey != "" || provider.AccessKeyID != "" || provider.SecretAccessKey != ""
	}
	if (cfg.OpenViking.APIKey != "" || hasProviderKey || cfg.Feishu != nil || cfg.Telegram.Token != "" || cfg.Tracing.PublicKey != "" || cfg.Tracing.SecretKey != "" || len(cfg.Tracing.Headers) != 0) && info.Mode().Perm() != 0600 {
		return Config{}, errors.New("configuration file with credentials must have mode 0600 (chmod 600)")
	}
	if cfg.Model.Ref != "" || cfg.SummaryModel != nil || cfg.MemoryModel != nil || len(cfg.Providers) != 0 {
		if err := cfg.ValidateModelRefs(); err != nil {
			return Config{}, err
		}
	}
	if err := cfg.OpenViking.Validate(); err != nil {
		return Config{}, err
	}
	return *cfg, nil
}

func (c Config) ValidateModelRefs() error {
	if err := c.validateModelRef("model", c.Model.Ref); err != nil {
		return err
	}
	if c.SummaryModel != nil {
		if err := c.validateModelRef("summary_model", c.SummaryModel.Ref); err != nil {
			return err
		}
	}
	if c.MemoryModel != nil {
		return c.validateModelRef("memory_model", c.MemoryModel.Ref)
	}
	return nil
}

func (c Config) validateModelRef(field, ref string) error {
	id, _, ok := SplitModelRef(ref)
	if !ok {
		return fmt.Errorf("%s.ref must be provider-id/model-id", field)
	}
	if _, found := c.Providers[id]; !found {
		return fmt.Errorf("%s.ref references an undefined provider", field)
	}
	return nil
}
