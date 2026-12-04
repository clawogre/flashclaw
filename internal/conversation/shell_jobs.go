package conversation

import (
	"context"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

type ShellJobScope struct {
	Key
	Generation int64
}

type ShellJobState string

const (
	ShellRunning            ShellJobState = "running"
	ShellExited             ShellJobState = "exited"
	ShellLaunchFailed       ShellJobState = "failed_to_start"
	ShellWaitFailed         ShellJobState = "failed_to_wait"
	ShellInterruptedRestart ShellJobState = "interrupted_by_restart"
	ShellInterruptedReset   ShellJobState = "interrupted_by_reset"
)

var ErrShellJobNotFound = errors.New("shell job not found in this session")

func validShellJobName(name string) bool {
	return strings.TrimSpace(name) != "" && utf8.ValidString(name) && utf8.RuneCountInString(name) <= 80 &&
		!strings.ContainsFunc(name, func(r rune) bool {
			return unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Bidi_Control)
		})
}

func ShellJobDisplayName(name string) string {
	if !validShellJobName(name) {
		return "未命名任务"
	}
	if runes := []rune(name); len(runes) > 10 {
		return string(runes[:10]) + "…"
	}
	return name
}

type ShellJobOutput struct {
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated"`
}

type ShellJob struct {
	ID       string        `json:"id"`
	Name     string        `json:"-"`
	State    ShellJobState `json:"state"`
	ExitCode *int          `json:"exit_code,omitempty"`
	ShellJobOutput
}

// ShellJobStore is an optional Telegram capability. Create and read require
// the current session. A running job can save its final state after a reset.
type ShellJobStore interface {
	ShellGeneration(context.Context, Key) (int64, error)
	CreateShellJob(ctx context.Context, scope ShellJobScope, id, name string) (bool, error)
	ReadShellJob(context.Context, ShellJobScope, string) (ShellJob, error)
	SaveShellJob(context.Context, ShellJobScope, ShellJob) error
	InterruptShellJobs(context.Context, int64) error
}

type ShellCompletionStore interface {
	ShellJobStore
	// RecordShellExit saves the wait result for a tracked command. It returns
	// true if the job's generation was still current and a completion was queued.
	RecordShellExit(context.Context, ShellJobScope, ShellJob) (bool, error)
	PendingShellCompletionTopics(context.Context, int64, int) ([]int, error)
	// TakeShellCompletions claims a bounded batch from the current generation.
	// A claim is final even if delivery fails or its outcome is unknown.
	TakeShellCompletions(context.Context, ShellJobScope, int) ([]ShellCompletion, error)
}
