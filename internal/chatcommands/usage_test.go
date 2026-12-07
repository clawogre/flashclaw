package chatcommands

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"flashclaw/internal/model"
)

func TestUsageLinesPartialData(t *testing.T) {
	queryErr := errors.New("fixture usage query failed")
	expires := time.Date(2026, time.December, 10, 12, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		usage model.AccountUsage
		err   error
		want  []string
	}{
		{"plan only", model.AccountUsage{Plan: "plus"}, queryErr, []string{"仅取得部分数据。", "套餐档位：plus", "额度窗口无数据。"}},
		{"status only", model.AccountUsage{Status: "active"}, queryErr, []string{"仅取得部分数据。", "订阅状态：active", "额度窗口无数据。"}},
		{"expiration only", model.AccountUsage{Expires: expires}, queryErr, []string{"仅取得部分数据。", "订阅到期：2026-12-10 12:30:00 UTC", "额度窗口无数据。"}},
		{"group without windows", model.AccountUsage{Groups: []model.UsageGroup{{Name: "AFP"}}}, queryErr, []string{"仅取得部分数据。", "AFP", "额度窗口无数据。"}},
		{"no data on error", model.AccountUsage{}, queryErr, []string{"查询失败。"}},
		{"no windows on success", model.AccountUsage{}, nil, []string{"额度窗口无数据。"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, UsageLines(tc.usage, tc.err))
		})
	}
}
