package codex

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"flashclaw/internal/model"
)

type localUsageResponse struct {
	Object string
	Quota  *struct {
		Reset int64 `json:"resets_at"`
		Pools []struct {
			Name                   string
			Limit, Used, Remaining *float64
			Unlimited              bool
		}
	}
	Models []struct {
		Model       string
		LiveLimited bool `json:"live_limited"`
	}
	Observed []struct {
		Model        string
		Requests     *uint64
		Errors       *uint64
		InputTokens  *uint64 `json:"input_tokens"`
		OutputTokens *uint64 `json:"output_tokens"`
	}
}

// Usage reads the proxy's current snapshot without caching it in FlashClaw.
func (p *LocalProxy) Usage(ctx context.Context) (model.AccountUsage, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	resp, err := p.request(ctx, http.MethodGet, "/usage", "application/json", nil)
	if err != nil {
		return model.AccountUsage{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return model.AccountUsage{}, fmt.Errorf("x-proxy usage HTTP %d", resp.StatusCode)
	}
	var snapshot localUsageResponse
	err = decodeJSONBody(resp.Body, &snapshot)
	if ctx.Err() != nil {
		return model.AccountUsage{}, ctx.Err()
	}
	if err != nil || snapshot.Object != "usage" || snapshot.Observed == nil {
		return model.AccountUsage{}, ErrLocalProxyProtocol
	}
	usage := model.XProxyUsage{HasQuota: snapshot.Quota != nil}
	if quota := snapshot.Quota; quota != nil {
		if quota.Pools == nil {
			return model.AccountUsage{}, ErrLocalProxyProtocol
		}
		if quota.Reset > 0 {
			usage.Reset = time.Unix(quota.Reset, 0)
		}
		for _, pool := range quota.Pools {
			name := model.ProviderLabel(pool.Name)
			if name == "" {
				return model.AccountUsage{}, ErrLocalProxyProtocol
			}
			value := model.XProxyPool{Name: name, Unlimited: pool.Unlimited}
			if !pool.Unlimited {
				if pool.Limit == nil || pool.Used == nil || pool.Remaining == nil || *pool.Limit < 0 {
					return model.AccountUsage{}, ErrLocalProxyProtocol
				}
				value.Limit, value.Used, value.Remaining = *pool.Limit, *pool.Used, *pool.Remaining
			}
			usage.Pools = append(usage.Pools, value)
		}
	}
	// The per-model cached amounts mirror the account's basic pool. Only
	// the independently observed rejection is useful here.
	for _, entry := range snapshot.Models {
		if !entry.LiveLimited {
			continue
		}
		name := model.ProviderLabel(entry.Model)
		if name == "" {
			return model.AccountUsage{}, ErrLocalProxyProtocol
		}
		usage.LiveLimited = append(usage.LiveLimited, name)
	}
	for _, entry := range snapshot.Observed {
		name := model.ProviderLabel(entry.Model)
		if name == "" || entry.Requests == nil || entry.Errors == nil || entry.InputTokens == nil || entry.OutputTokens == nil {
			return model.AccountUsage{}, ErrLocalProxyProtocol
		}
		usage.Observed = append(usage.Observed, model.XProxyObserved{
			Model: name, Requests: *entry.Requests, Errors: *entry.Errors,
			InputTokens: *entry.InputTokens, OutputTokens: *entry.OutputTokens,
		})
	}
	return model.AccountUsage{XProxy: &usage}, nil
}
