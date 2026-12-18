package model

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode"
)

var ErrUsageUnsupported = errors.New("provider usage is unsupported")

type UsageQuery func(context.Context) (AccountUsage, error)

type AccountUsage struct {
	Plan, Status string
	Expires      time.Time
	Groups       []UsageGroup
	XProxy       *XProxyUsage
	AProxy       *AProxyUsage
}

type SnapshotStatus struct {
	FileModified      time.Time
	Fallback, Invalid bool
}

type AProxyUsage struct {
	ModelsStatus, QuotaStatus SnapshotStatus
	Models                    []AProxyModelLoad
	Monthly                   *AProxyQuota
}

type AProxyModelLoad struct {
	Name, Load, Factor string
}

type AProxyQuota struct {
	Total, Used, Remaining float64
	Unit                   string
	Reset                  time.Time
}

// XProxyUsage separates the upstream account quota from local process counters.
type XProxyUsage struct {
	HasQuota    bool
	Reset       time.Time
	Pools       []XProxyPool
	LiveLimited []string
	Observed    []XProxyObserved
}

type XProxyPool struct {
	Name                   string
	Limit, Used, Remaining float64
	Unlimited              bool
}

type XProxyObserved struct {
	Model                                       string
	Requests, Errors, InputTokens, OutputTokens uint64
}

type UsageGroup struct {
	Name, Feature string
	Windows       []UsageWindow
}

type UsageWindow struct {
	Name              string
	Duration          time.Duration
	Reset             time.Time
	UsedPercent       *float64
	RemainingPercent  *float64
	Quota, Used, Left string // Decimal AFP values. Empty means unavailable.
}

// ProviderLabel bounds an upstream label and removes line breaks and formatting controls.
func ProviderLabel(value string, secrets ...string) string {
	for _, secret := range secrets {
		if secret != "" && strings.Contains(value, secret) {
			return ""
		}
	}
	var label strings.Builder
	count := 0
	for _, r := range value {
		if count == 64 {
			label.WriteRune('…')
			break
		}
		if !unicode.IsGraphic(r) || unicode.IsSpace(r) {
			r = ' '
		}
		label.WriteRune(r)
		count++
	}
	return strings.TrimSpace(label.String())
}
