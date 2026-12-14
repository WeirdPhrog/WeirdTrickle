package iptables

import (
	"context"
	"sync"
	"time"
)

// IPv4 and IPv6 share a limit on time spent waiting for xtables during
// startup. Reading configuration and filling large ipsets do not consume it.
type retryBudget struct {
	ctx       context.Context
	mu        sync.Mutex
	remaining time.Duration
}

// StartupRetries returns a function that restores the normal per-operation
// limit before accepting API requests.
func StartupRetries(ctx context.Context, tables ...*IPTables) func() {
	set := func(policy *retryBudget) {
		for _, ipt := range tables {
			if ipt != nil {
				ipt.sync.Lock()
				ipt.startup = policy
				ipt.sync.Unlock()
			}
		}
	}
	set(&retryBudget{ctx: ctx, remaining: 30 * time.Second})
	return func() { set(nil) }
}

// Called under ipt.sync. Always try once, even during shutdown cleanup.
// A commit retries its whole transaction, never just the stale restore.
func (ipt *IPTables) retryLock(attempt func() error) error {
	budget := ipt.startup
	if budget == nil {
		budget = &retryBudget{ctx: context.Background(), remaining: 3 * time.Second}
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
