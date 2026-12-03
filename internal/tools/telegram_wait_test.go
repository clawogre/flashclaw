package tools

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestTelegramWaitBounds(t *testing.T) {
	for _, tc := range []struct {
		name, args string
		duration   time.Duration
	}{
		{"default", `{}`, 15 * time.Second},
		{"minimum", `{"seconds":1}`, time.Second},
		{"maximum", `{"seconds":60}`, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var reports int
				ctx := WithActivitySink(t.Context(), func(name, detail string) {
					reports++
					if name != "wait_for" || detail != strconv.Itoa(int(tc.duration/time.Second)) {
						t.Errorf("unexpected wait progress %q %q", name, detail)
					}
				})
				ctx = WithTelegramWait(ctx, func(ctx context.Context) WaitReason {
					if reports != 1 {
						t.Errorf("wait started after %d reports, want one", reports)
					}
					<-ctx.Done()
					return ""
				})
				turn := ForTurn(ctx, nil)
				if turn.IsTerminal("wait_for") {
					t.Fatal("wait_for is advertised as terminal")
				}
				start := time.Now()
				got := turn.Execute(ctx, "wait_for", tc.args)
				if reports != 1 {
					t.Errorf("wait reported %d times, want one", reports)
				}
				if got.Output != `{"reason":"timeout"}` || got.Terminal != nil || time.Since(start) != tc.duration {
					t.Fatalf("wait result = %+v after %s, want timeout after %s", got, time.Since(start), tc.duration)
				}
			})
		})
	}
}

func TestTelegramWaitRejectsInvalidArguments(t *testing.T) {
	ctx := WithTelegramWait(t.Context(), func(context.Context) WaitReason {
		t.Error("wait started with invalid arguments")
		return WaitFollowUp
	})
	turn := ForTurn(ctx, nil)
	for _, tc := range []struct{ name, args string }{
		{"zero", `{"seconds":0}`},
		{"negative", `{"seconds":-1}`},
		{"above maximum", `{"seconds":61}`},
		{"overflow", `{"seconds":9999999999999999999999999999}`},
		{"null seconds", `{"seconds":null}`},
		{"fraction", `{"seconds":1.5}`},
		{"string", `{"seconds":"private"}`},
		{"unknown member", `{"extra":"private"}`},
		{"duplicate member", `{"seconds":1,"seconds":2}`},
		{"null object", `null`},
		{"array", `[]`},
		{"trailing data", `{} {}`},
		{"malformed object", `{"seconds":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := turn.Execute(ctx, "wait_for", tc.args)
			if got.Terminal != nil || !strings.Contains(got.Output, `"error":`) || strings.Contains(got.Output, "private") {
				t.Fatalf("invalid wait result = %+v", got)
			}
		})
	}
}
