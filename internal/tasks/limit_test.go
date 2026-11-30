package tasks

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestManagedTaskRuntimeBudgetAndServiceCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, stop := context.WithCancel(t.Context())
		defer stop()
		m := Manager{ctx: service, queue: []job{{id: 1}, {id: 2}}}
		_, job := m.take()
		finish := m.cancelActive
		defer finish()
		deadline, ok := job.Deadline()
		if !ok || time.Until(deadline) != 3*time.Hour {
			t.Fatalf("managed task deadline = %v", deadline)
		}
		time.Sleep(66 * time.Minute)
		if job.Err() != nil {
			t.Fatalf("task ended during a 66-minute workflow: %v", job.Err())
		}
		<-job.Done()
		if outcome := stoppedOutcome(job); outcome.Status != Failed || outcome.Diagnostic != TimeLimit {
			t.Fatalf("task time limit outcome = %+v", outcome)
		}
		_, next := m.take()
		stop()
		if outcome := stoppedOutcome(next); outcome.Status != Interrupted {
			t.Fatalf("service shutdown outcome = %+v", outcome)
		}
	})
}
