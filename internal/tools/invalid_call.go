package tools

import (
	"context"
	"errors"

	"flashclaw/internal/conversation"
)

type invalidToolCallSinkKey struct{}
type invalidArgumentsReporterKey struct{}

// WithInvalidToolCallSink observes model mistakes separately from tool activity
// and operational errors. A sink must treat the arguments as display-only data.
func WithInvalidToolCallSink(ctx context.Context, report func(name, arguments string)) context.Context {
	return context.WithValue(ctx, invalidToolCallSinkKey{}, report)
}

// ReportInvalidToolCall passes the model's name and arguments to the progress renderer.
func ReportInvalidToolCall(ctx context.Context, name, arguments string) {
	if conversation.IsIncognito(ctx) {
		return
	}
	if report, _ := ctx.Value(invalidToolCallSinkKey{}).(func(string, string)); report != nil && ctx.Err() == nil {
		report(name, arguments)
	}
}

// ValidFunctionName checks that an unadvertised name can be echoed on the wire.
func ValidFunctionName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// UnadvertisedCall returns a tool result without invoking an executor.
func UnadvertisedCall(ctx context.Context, call conversation.ToolCall, position int) TurnResult {
	ReportInvalidToolCall(ctx, call.Name, call.Arguments)
	conversation.LogToolExecution(ctx, call, position, "skipped", "tool_unavailable")
	return TurnResult{Output: `{"error":"tool is not available in this turn; choose a tool from the current list"}`}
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
	if _, ok := errors.AsType[invalidArgumentsError](err); ok {
		reportInvalidArguments(ctx)
	}
}
