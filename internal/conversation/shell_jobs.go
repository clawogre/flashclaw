package conversation

import (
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

// ShellJobProgressName formats the common start, query, and exit preview.
func ShellJobProgressName(name string) string {
	if !validShellJobName(name) {
		return "未命名任务"
	}
	const edge = 10
	if runes := []rune(name); len(runes) > 2*edge {
		return string(runes[:edge]) + "…" + string(runes[len(runes)-edge:])
	}
	return name
}

// MaxShellOutputBytes caps each captured or persisted shell output stream.
const MaxShellOutputBytes = 16 << 10

type ShellJobOutput struct {
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated"`
}

// ShellJobLastLines is a live-only snapshot; it is not stored with the job.
type ShellJobLastLines struct {
	StdoutLastLine *string `json:"stdout_last_line"`
	StderrLastLine *string `json:"stderr_last_line"`
}

type ShellJob struct {
	LastLines *ShellJobLastLines `json:"-"`
	ID        string             `json:"id"`
	Name      string             `json:"-"`
	State     ShellJobState      `json:"state"`
	ExitCode  *int               `json:"exit_code,omitempty"`
	ShellJobOutput
}
