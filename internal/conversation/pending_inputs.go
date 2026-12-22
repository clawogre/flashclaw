package conversation

import "context"

// PendingInputReceipts belongs to one serial turn. The IDs refer only to
// authenticated native inputs detached for that turn, not to queued work.
type PendingInputReceipts struct {
	ids []int64
	ack func(context.Context, []int64) error
}

type pendingInputKey struct{}
type pendingTransportKey struct{}

func WithPendingInputReceipts(ctx context.Context, ack func(context.Context, []int64) error) (context.Context, *PendingInputReceipts) {
	r := &PendingInputReceipts{ack: ack}
	return context.WithValue(ctx, pendingInputKey{}, r), r
}

func (r *PendingInputReceipts) Include(id int64) {
	if r != nil && id > 0 {
		r.ids = append(r.ids, id)
	}
}

// InputTransport marks only the actual dialogue inference request. A manual
// compaction or other nested model call must not retire a user's input.
func InputTransport(ctx context.Context) context.Context {
	if r, _ := ctx.Value(pendingInputKey{}).(*PendingInputReceipts); r != nil && len(r.ids) != 0 {
		return context.WithValue(ctx, pendingTransportKey{}, r)
	}
	return ctx
}

func acknowledgeInputTransport(ctx context.Context) error {
	r, _ := ctx.Value(pendingTransportKey{}).(*PendingInputReceipts)
	if r == nil || len(r.ids) == 0 {
		return nil
	}
	if err := r.ack(ctx, r.ids); err != nil {
		return err
	}
	r.ids = nil
	return nil
}
