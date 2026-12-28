package iptables

import (
	"context"
	"errors"
	"sync"
	"time"
)

const lockWait = 3 * time.Second

// Count only time spent waiting for xtables, shared across both families.
type retryBudget struct {
	ctx       context.Context
	mu        sync.Mutex
	remaining time.Duration
}

func setRetries(budget *retryBudget, tables ...*IPTables) {
	for _, ipt := range tables {
		if ipt != nil {
			ipt.sync.Lock()
			ipt.retries = budget
			ipt.sync.Unlock()
		}
	}
}

// StartupRetries returns a function that restores the normal per-operation
// limit before accepting API requests.
func StartupRetries(ctx context.Context, tables ...*IPTables) func() {
	setRetries(&retryBudget{ctx: ctx, remaining: 30 * time.Second}, tables...)
	return func() { setRetries(nil, tables...) }
}

// CleanupRetries starts a fresh, shared allowance even if startup was
// cancelled or exhausted its wait. Never renew it for individual groups.
func CleanupRetries(tables ...*IPTables) {
	setRetries(&retryBudget{ctx: context.Background(), remaining: lockWait}, tables...)
}

// IsBusy reports that a command gave up because of the xtables lock or a
// cancelled wait for it, which says nothing about the tables themselves.
func IsBusy(err error) bool {
	return isLockFailure(err) || errors.Is(err, context.Canceled)
}

// Called under ipt.sync. Always try once, even during shutdown cleanup.
// A commit retries its whole transaction, never just the stale restore.
func (ipt *IPTables) retryLock(attempt func() error) error {
	budget := ipt.retries
	if budget == nil {
		budget = &retryBudget{ctx: context.Background(), remaining: lockWait}
	}
	for delay := 100 * time.Millisecond; ; delay = min(2*delay, 2*time.Second) {
		err := attempt()
		if err == nil || !isLockFailure(err) {
			return err
		}
		budget.mu.Lock()
		wait := min(delay, budget.remaining)
		budget.remaining -= wait
		budget.mu.Unlock()
		if wait <= 0 {
			return err
		}
		select {
		case <-budget.ctx.Done():
			return budget.ctx.Err()
		case <-time.After(wait):
		}
		if err := budget.ctx.Err(); err != nil {
			return err
		}
	}
}
