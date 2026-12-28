package iptables

import (
	"context"
	"sync"
	"time"
)

const lockWait = 3 * time.Second

// Count only time spent waiting between attempts, shared across both families.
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

// Called under ipt.sync. Always try once, even during shutdown cleanup.
func (ipt *IPTables) retryLock(attempt func() error) error {
	return ipt.retry(0, attempt)
}

// The firmware may rebuild a table between our save and restore. The restore
// then fails on a missing chain or an outdated table, whether or not both sides
// take the xtables lock. The messages vary and match those of a wrong rule, so a
// commit repeats its whole transaction a few times after any failed command.
const conflictRetries = 3

func (ipt *IPTables) retryCommit(attempt func() error) error {
	return ipt.retry(conflictRetries, attempt)
}

func (ipt *IPTables) retry(conflicts int, attempt func() error) error {
	budget := ipt.retries
	if budget == nil {
		budget = &retryBudget{ctx: context.Background(), remaining: lockWait}
	}
	for delay := 100 * time.Millisecond; ; delay = min(2*delay, 2*time.Second) {
		err := attempt()
		if err == nil {
			return nil
		}
		if !isLockFailure(err) {
			if conflicts == 0 || !mayBeConflict(err) {
				return err
			}
			conflicts--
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
