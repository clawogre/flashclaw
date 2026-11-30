package tasks

import (
	"context"
	"errors"
	"time"
)

const SendTimeout = 5 * time.Second

type Sender func(context.Context, Task) error

func (m *Manager) Dispatch(acknowledge, notify Sender) {
	for m.ctx.Err() == nil {
		dbCtx, cancel := context.WithTimeout(m.ctx, dbTimeout)
		task, err := m.store.NextTaskNotification(dbCtx, m.owner)
		cancel()

		// Any acknowledgement for this terminal row was published before the
		// row became terminal. Drain a bounded snapshot before claiming it.
		for range len(m.acks) {
			if m.ctx.Err() != nil {
				return
			}
			ack := <-m.acks
			if err := m.send(acknowledge, ack); err != nil && m.ctx.Err() == nil {
				m.warn("Background task acknowledgement failed", err)
			}
		}
		if m.ctx.Err() != nil {
			return
		}
		if errors.Is(err, ErrNotFound) {
			select {
			case <-m.ctx.Done():
				return
			case <-m.sendReady:
				continue
			}
		}
		if err == nil {
			err = m.notify(task, notify)
		}
		if err != nil && m.ctx.Err() == nil {
			m.warn("Background task notification state write or read failed", err)
			// Retry storage access after a short delay. A row already claimed
			// for delivery is never selected again, including on recovery.
			timer := time.NewTimer(time.Second)
			select {
			case <-m.ctx.Done():
				timer.Stop()
			case <-timer.C:
			}
		}
	}
}

func (m *Manager) notify(task Task, notify Sender) error {
	ctx, cancel := context.WithTimeout(m.ctx, dbTimeout)
	claimed, err := m.store.AttemptTaskNotification(ctx, m.owner, task.ID)
	cancel()
	if err != nil || !claimed {
		return err
	}
	if err := m.send(notify, task); err != nil {
		if m.ctx.Err() == nil {
			m.warn("Background task notification unconfirmed", err)
		}
		return nil
	}
	ctx, cancel = context.WithTimeout(context.WithoutCancel(m.ctx), dbTimeout)
	defer cancel()
	return m.store.ConfirmTaskNotification(ctx, m.owner, task.ID)
}

func (m *Manager) send(send Sender, task Task) error {
	ctx, cancel := context.WithTimeout(m.ctx, SendTimeout)
	defer cancel()
	return send(ctx, task)
}
