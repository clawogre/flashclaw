package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"flashclaw/internal/conversation"
)

type invalidToolCallSinkKey struct{}
type invalidArgumentsReporterKey struct{}

// WithInvalidToolCallSink observes model mistakes separately from tool activity
// and operational errors. A sink must treat the arguments as display-only data.
func WithInvalidToolCallSink(ctx context.Context, report func(name, arguments string)) context.Context {
	return context.WithValue(ctx, invalidToolCallSinkKey{}, report)
}

type invalidToolCallSecretsKey struct{}

// WithInvalidToolCallSecrets protects credentials belonging to the active provider.
func WithInvalidToolCallSecrets(ctx context.Context, secrets ...string) context.Context {
	return context.WithValue(ctx, invalidToolCallSecretsKey{}, secrets)
}

func ReportInvalidToolCall(ctx context.Context, name, arguments string) {
	reportInvalidToolCall(ctx, ctx, name, arguments)
}

// Scope controls delivery; the call may also carry transient transport credentials.
func reportInvalidToolCall(scope, call context.Context, name, arguments string) {
	if conversation.IsIncognito(scope) {
		return
	}
	if report, _ := scope.Value(invalidToolCallSinkKey{}).(func(string, string)); report != nil && scope.Err() == nil {
		secrets, _ := call.Value(invalidToolCallSecretsKey{}).([]string)
		for _, secret := range secrets {
			if secret == "" {
				continue
			}
			name = strings.ReplaceAll(name, secret, "[已隐藏]")
			arguments = strings.ReplaceAll(arguments, secret, "[已隐藏]")
			if strings.ContainsRune(arguments, '\\') && argumentsContainSecret(arguments, secret) {
				arguments = "[已隐藏]"
			}
		}
		report(name, arguments)
	}
}

// Decode individual JSON string tokens too, including tokens in otherwise
// malformed arguments. This keeps escaped provider credentials out of chat.
func argumentsContainSecret(args, secret string) bool {
	for len(args) != 0 {
		start := strings.IndexByte(args, '"')
		if start < 0 {
			return false
		}
		end := start + 1
		for end < len(args) && args[end] != '"' {
			if args[end] == '\\' {
				end++
			}
			end++
		}
		if end >= len(args) {
			return false
		}
		var value string
		if json.Unmarshal([]byte(args[start:end+1]), &value) == nil && strings.Contains(value, secret) {
			return true
		}
		args = args[end+1:]
	}
	return false
}

func withInvalidArgumentsReporter(ctx context.Context, report func()) context.Context {
	return context.WithValue(ctx, invalidArgumentsReporterKey{}, report)
}

func reportInvalidArguments(ctx context.Context) {
	if report, _ := ctx.Value(invalidArgumentsReporterKey{}).(func()); report != nil && ctx.Err() == nil {
		report()
	}
}

// Keep the existing tool error text but distinguish rejected arguments from a
// call that passed validation and then failed while accessing a resource.
type invalidArgumentsError string

func (e invalidArgumentsError) Error() string { return string(e) }

func observeArgumentError(ctx context.Context, err error) {
	var invalid invalidArgumentsError
	if errors.As(err, &invalid) {
		reportInvalidArguments(ctx)
	}
}
