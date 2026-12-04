package ark

import (
	"context"
	"errors"
	"math/big"
	"regexp"
	"strings"
	"time"

	"git.wolfogre.com/clawogre/flashclaw/internal/model"
)

type afpWindow struct {
	Quota, Used string
	ResetTime   *int64
}

func (m *Management) Usage(ctx context.Context) (model.AccountUsage, error) {
	var plan struct{ PlanType, Status, EndTime string }
	var usage struct {
		PlanType                                     string
		AFPFiveHour, AFPDaily, AFPWeekly, AFPMonthly *afpWindow
	}
	planErr := m.request(ctx, "GetPersonalPlan", `{"Plan":"AgentPlan"}`, &plan)
	usageErr := m.request(ctx, "GetAFPUsage", `{}`, &usage)
	var result model.AccountUsage
	if planErr == nil {
		result.Plan, result.Status = m.label(plan.PlanType), m.label(plan.Status)
		result.Expires, _ = time.Parse(time.RFC3339Nano, plan.EndTime)
	}
	if usageErr == nil {
		if result.Plan == "" {
			result.Plan = m.label(usage.PlanType)
		}
		group := model.UsageGroup{Name: "AFP"}
		for _, item := range []struct {
			name string
			data *afpWindow
		}{{"5 小时", usage.AFPFiveHour}, {"日", usage.AFPDaily}, {"周", usage.AFPWeekly}, {"月", usage.AFPMonthly}} {
			if item.data != nil {
				group.Windows = append(group.Windows, m.window(item.name, *item.data))
			}
		}
		if len(group.Windows) > 0 {
			result.Groups = []model.UsageGroup{group}
		}
	}
	return result, errors.Join(planErr, usageErr)
}

var decimalAFP = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)

func (m *Management) window(name string, w afpWindow) model.UsageWindow {
	out := model.UsageWindow{Name: name}
	if w.ResetTime != nil {
		out.Reset = time.UnixMilli(*w.ResetTime)
	}
	if len(w.Quota) <= 64 && decimalAFP.MatchString(w.Quota) && m.label(w.Quota) != "" {
		out.Quota = w.Quota
	}
	if len(w.Used) <= 64 && decimalAFP.MatchString(w.Used) && m.label(w.Used) != "" {
		out.Used = w.Used
	}
	if out.Quota != "" && out.Used != "" {
		quota, _ := new(big.Rat).SetString(out.Quota)
		used, _ := new(big.Rat).SetString(out.Used)
		_, quotaFraction, _ := strings.Cut(out.Quota, ".")
		_, usedFraction, _ := strings.Cut(out.Used, ".")
		left := quota.Sub(quota, used)
		if left.Sign() < 0 {
			left.SetInt64(0)
		}
		out.Left = left.FloatString(max(len(quotaFraction), len(usedFraction)))
		if m.label(out.Left) == "" {
			out.Left = ""
		}
	}
	return out
}
