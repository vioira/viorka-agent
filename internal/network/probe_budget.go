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
	if err := ctx.Err(); err != nil || b == nil {
		return err
	}
	select {
	case b.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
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
