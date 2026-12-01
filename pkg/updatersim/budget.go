package updatersim

import (
	"context"
	"sync"
	"time"
)

// budgetCtx is a phase deadline (cycle, product, self-update, relay pull) that
// a healthy download pushes back. Time spent moving artifact bytes at or above
// the minimum speed is not charged to the phase, so a large artifact on a slow
// but steady link completes, while a stalled or crawling download is still cut
// by the transfer guard and everything else in the phase keeps its deadline.
//
// Err reports context.DeadlineExceeded when the budget runs out, like a
// context.WithTimeout, and Deadline reports the current (extended) deadline.
type budgetCtx struct {
	context.Context // parent: values and cancellation

	mu       sync.Mutex
	deadline time.Time
	timer    *time.Timer
	done     chan struct{}
	err      error
}

type budgetKey struct{}

// withBudget returns a context that expires d from now unless extendBudgets
// pushes it back. Cancelling the parent or calling the returned function ends
// it early.
func withBudget(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	b := &budgetCtx{
		Context:  parent,
		deadline: time.Now().Add(d),
		done:     make(chan struct{}),
	}
	b.mu.Lock()
	b.timer = time.AfterFunc(d, b.expire)
	b.mu.Unlock()
	stop := context.AfterFunc(parent, func() { b.finish(parent.Err()) })
	return b, func() {
		stop()
		b.finish(context.Canceled)
	}
}

// expire runs when the timer fires. An extension that raced the timer has
// already moved the deadline and re-armed the timer, so it is not an expiry.
func (b *budgetCtx) expire() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil || time.Now().Before(b.deadline) {
		return
	}
	b.end(context.DeadlineExceeded)
}

func (b *budgetCtx) finish(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err == nil {
		b.end(err)
	}
}

func (b *budgetCtx) end(err error) {
	b.err = err
	b.timer.Stop()
	close(b.done)
}

func (b *budgetCtx) extend(d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil || d <= 0 {
		return
	}
	b.deadline = b.deadline.Add(d)
	b.timer.Reset(time.Until(b.deadline))
}

func (b *budgetCtx) Deadline() (time.Time, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.deadline, true
}

func (b *budgetCtx) Done() <-chan struct{} { return b.done }

func (b *budgetCtx) Err() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.err
}

func (b *budgetCtx) Value(key any) any {
	if key == (budgetKey{}) {
		return b
	}
	return b.Context.Value(key)
}

// extendBudgets pushes back every budget ctx runs under (a product inside a
// cycle extends both) by d.
func extendBudgets(ctx context.Context, d time.Duration) {
	for b, _ := ctx.Value(budgetKey{}).(*budgetCtx); b != nil; b, _ = b.Context.Value(budgetKey{}).(*budgetCtx) {
		b.extend(d)
	}
}
