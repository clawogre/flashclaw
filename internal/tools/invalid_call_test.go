package tools

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInvalidCallProgressDistinguishesArgumentsFromToolFailures(t *testing.T) {
	var rejected [][2]string
	ctx := WithInvalidToolCallSink(t.Context(), func(name, args string) {
		rejected = append(rejected, [2]string{name, args})
	})
	turn := ForTurn(ctx, New(t.TempDir()))
	for _, tc := range []struct{ name, args string }{
		{"read_file", `{"path":123}`},
		{"read_file", `{"path":""}`},
		{"read_file", `{"path":"missing-file.txt"}`},
	} {
		result := turn.Execute(ctx, tc.name, tc.args)
		require.Contains(t, result.Output, `"error"`)
	}
	require.Equal(t, [][2]string{{"read_file", `{"path":123}`}, {"read_file", `{"path":""}`}}, rejected)

	ReportInvalidToolCall(WithInvalidToolCallSecrets(ctx, "fixture-secret"), "fixture-secret", `{"x":"fixture-\u0073ecret"`)
	require.Equal(t, [2]string{"[已隐藏]", "[已隐藏]"}, rejected[2])
}
