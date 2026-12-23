package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"unicode"

	"flashclaw/internal/model"
)

const (
	// The catalog uses the client version to select compatible model metadata.
	catalogClientVersion = "0.180.0"
	maxCatalogBytes      = 8 << 20
)

// DiscoverModels uses the OAuth login and sends only the catalog request.
func (s *Session) DiscoverModels(ctx context.Context) ([]model.CatalogEntry, error) {
	cred, err := s.credentials(ctx)
	if err != nil {
		return nil, err
	}
	base, ok := strings.CutSuffix(s.client.endpoints.responses, "/responses")
	if !ok {
		return nil, errors.New("invalid Codex catalog base URL")
	}
	query := url.Values{"client_version": {catalogClientVersion}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/models?"+query.Encode(), nil)
	if err != nil {
		return nil, errors.New("create Codex model catalog request")
	}
	req.Header.Set("Authorization", "Bearer "+cred.Access)
	req.Header.Set("ChatGPT-Account-Id", cred.Account)
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := s.client.http.Do(req)
	if err != nil {
		return nil, errors.New("request Codex model catalog")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("request Codex model catalog: HTTP %d", resp.StatusCode)
	}
	var result struct {
		Models *[]struct {
			Slug   string `json:"slug"`
			Levels []struct {
				Effort string `json:"effort"`
			} `json:"supported_reasoning_levels"`
		} `json:"models"`
	}
	body, err := model.ReadProviderErrorBody(resp, maxCatalogBytes)
	if err != nil || len(body) > maxCatalogBytes || json.Unmarshal(body, &result) != nil || result.Models == nil {
		return nil, errors.New("invalid Codex model catalog response")
	}
	entries := make([]model.CatalogEntry, 0, len(*result.Models))
	for _, item := range *result.Models {
		if len(item.Slug) > 256 || model.ProviderLabel(item.Slug, cred.Access, cred.Refresh, cred.Account) == "" ||
			strings.ContainsFunc(item.Slug, func(r rune) bool { return !unicode.IsGraphic(r) || unicode.IsSpace(r) }) {
			continue
		}
		var efforts []string
		if item.Levels != nil {
			efforts = make([]string, 0, len(item.Levels))
			for _, level := range item.Levels {
				if model.ProviderLabel(level.Effort, cred.Access, cred.Refresh, cred.Account) != "" {
					efforts = append(efforts, level.Effort)
				}
			}
		}
		entries = append(entries, model.CatalogEntry{ID: item.Slug, Efforts: efforts})
	}
	return entries, nil
}
