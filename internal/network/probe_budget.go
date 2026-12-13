package network

import "context"

// ProbeBudget bounds optional outbound diagnostics. A nil budget permits work
// immediately. Management traffic does not use this budget.
type ProbeBudget struct {
	slots chan struct{}
}

func NewProbeBudget(limit int) *ProbeBudget {
	return &ProbeBudget{slots: make(chan struct{}, limit)}
}

func (b *ProbeBudget) Limit() int { return cap(b.slots) }

func (b *ProbeBudget) Acquire(ctx context.Context) error {
	_, err := b.AcquireWith(ctx, nil)
	return err
}

// AcquireWith prefers a dedicated slot, then waits for either pool. Release
// the returned budget so a shared slot can never be returned to the wrong pool.
func (b *ProbeBudget) AcquireWith(ctx context.Context, dedicated *ProbeBudget) (*ProbeBudget, error) {
	if err := ctx.Err(); err != nil || b == nil {
		return nil, err
	}
	var extra chan struct{}
	if dedicated != nil {
		if dedicated.TryAcquire() {
			return dedicated, nil
		}
		extra = dedicated.slots
	}
	select {
	case b.slots <- struct{}{}:
		return b, nil
	case extra <- struct{}{}:
		return dedicated, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *ProbeBudget) TryAcquire() bool {
	if b == nil {
		return true
	}
	select {
	case b.slots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (b *ProbeBudget) Release() {
	if b != nil {
		<-b.slots
	}
}
