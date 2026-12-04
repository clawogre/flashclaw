package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"git.wolfogre.com/clawogre/flashclaw/internal/model"
)

type usageWindow struct {
	UsedPercent *float64 `json:"used_percent"`
	Seconds     *int64   `json:"limit_window_seconds"`
	ResetAt     *int64   `json:"reset_at"`
}

type rateLimit struct {
	Primary   *usageWindow `json:"primary_window"`
	Secondary *usageWindow `json:"secondary_window"`
}

func (s *Session) Usage(ctx context.Context) (model.AccountUsage, error) {
	var result model.AccountUsage
	base, ok := strings.CutSuffix(s.client.endpoints.responses, "/codex/responses")
	if !ok {
		return result, errors.New("invalid Codex usage base URL")
	}
	cred, err := s.credentials(ctx)
	if err != nil {
		return result, errors.New("load Codex usage login")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/wham/usage", nil)
	if err != nil {
		return result, errors.New("create Codex usage request")
	}
	req.Header.Set("Authorization", "Bearer "+cred.Access)
	req.Header.Set("ChatGPT-Account-Id", cred.Account)
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := s.client.http.Do(req)
	if err != nil {
		return result, errors.New("request Codex usage")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return result, fmt.Errorf("request Codex usage: HTTP %d", resp.StatusCode)
	}
	var payload struct {
		Plan       string     `json:"plan_type"`
		Rate       *rateLimit `json:"rate_limit"`
		Additional []*struct {
			Name    string     `json:"limit_name"`
			Feature string     `json:"metered_feature"`
			Rate    *rateLimit `json:"rate_limit"`
		} `json:"additional_rate_limits"`
	}
	const maxUsageBytes = 1 << 20
	body, err := model.ReadProviderErrorBody(resp, maxUsageBytes)
	if err != nil || len(body) > maxUsageBytes || json.Unmarshal(body, &payload) != nil {
		return result, errors.New("invalid Codex usage response")
	}
	label := func(value string) string {
		return model.ProviderLabel(value, cred.Access, cred.Refresh, cred.Account)
	}
	result.Plan = label(payload.Plan)
	if payload.Rate != nil {
		result.Groups = append(result.Groups, payload.Rate.group("Codex", ""))
	}
	for _, item := range payload.Additional {
		if item == nil {
			continue
		}
		name := label(item.Name)
		if name == "" {
			name = "附加额度"
		}
		if item.Rate == nil {
			result.Groups = append(result.Groups, model.UsageGroup{Name: name, Feature: label(item.Feature)})
		} else {
			result.Groups = append(result.Groups, item.Rate.group(name, label(item.Feature)))
		}
	}
	return result, nil
}

func (r rateLimit) group(name, feature string) model.UsageGroup {
	group := model.UsageGroup{Name: name, Feature: feature}
	for _, item := range []struct {
		name string
		data *usageWindow
	}{{"主要窗口", r.Primary}, {"次要窗口", r.Secondary}} {
		if item.data == nil {
			continue
		}
		data := item.data
		window := model.UsageWindow{Name: item.name}
		if data.Seconds != nil && *data.Seconds > 0 && *data.Seconds <= int64((1<<63-1)/time.Second) {
			window.Duration = time.Duration(*data.Seconds) * time.Second
		}
		if data.ResetAt != nil {
			window.Reset = time.Unix(*data.ResetAt, 0)
		}
		if data.UsedPercent != nil && *data.UsedPercent >= 0 {
			window.UsedPercent = data.UsedPercent
		}
		group.Windows = append(group.Windows, window)
	}
	return group
}
