package main

import (
	"context"
	"errors"
	"sync"
	"time"
)

// The pool exposes two strategies over the same accounts:
//
//   - failover keeps traffic on the first usable account in saved order and only
//     moves to the next one when the upstream refuses it.
//   - balance spreads requests round-robin so a burst is not pinned to one
//     account.
//
// Both share the same health ranking: healthy accounts first, then rate-limited
// accounts inside their cooldown, then accounts marked exhausted. The last rank
// still gets tried so a client sees the account's own error instead of an opaque
// pool failure.
const (
	AccountModeFailover = "failover"
	AccountModeBalance  = "balance"
)

const accountCooldown = 60 * time.Second

var errNoAccount = errors.New("no_enabled_account")
var errPoolBusy = errors.New("account_concurrency_limit")

// Lease is one reserved slot on one account. Release must always be called,
// including on failure, or the slot leaks for the life of the process.
type Lease struct {
	Account Account
	app     *App
	once    sync.Once
}

func (l *Lease) Release() {
	if l == nil || l.app == nil {
		return
	}
	l.once.Do(func() {
		l.app.mu.Lock()
		if l.app.busy[l.Account.ID] > 0 {
			l.app.busy[l.Account.ID]--
		}
		l.app.mu.Unlock()
	})
}

func (a *App) poolMode() string {
	if mode := a.store.accountMode(); mode == AccountModeFailover || mode == AccountModeBalance {
		return mode
	}
	if a.cfg.AccountMode == AccountModeBalance {
		return AccountModeBalance
	}
	return AccountModeFailover
}

// pick reserves a slot, waiting up to cfg.QueueWait when the pool is merely
// saturated. It never blocks forever: an empty pool fails immediately.
func (a *App) pick(ctx context.Context, exclude map[string]bool) (*Lease, error) {
	deadline := time.Now().Add(a.cfg.QueueWait)
	mode := a.poolMode()
	for {
		a.mu.Lock()
		accounts, any := a.store.enabled()
		acc, ok := a.reserveSlot(accounts, exclude, mode)
		a.mu.Unlock()
		if ok {
			return &Lease{Account: acc, app: a}, nil
		}
		if !any {
			return nil, errNoAccount
		}
		if !time.Now().Before(deadline) {
			return nil, errPoolBusy
		}
		wait := 50 * time.Millisecond
		if remaining := time.Until(deadline); remaining < wait {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// reserveSlot must be called with a.mu held.
func (a *App) reserveSlot(accounts []Account, exclude map[string]bool, mode string) (Account, bool) {
	if len(accounts) == 0 {
		return Account{}, false
	}
	order := a.accountOrder(accounts, mode)
	now := time.Now()
	for rank := 0; rank < 3; rank++ {
		for _, i := range order {
			acc := accounts[i]
			if exclude[acc.ID] || a.accountRank(acc, now) != rank {
				continue
			}
			if a.busy[acc.ID] >= a.cfg.Concurrency {
				continue
			}
			if a.cfg.MinInterval > 0 {
				if last, ok := a.lastUsed[acc.ID]; ok && now.Sub(last) < a.cfg.MinInterval {
					continue
				}
			}
			a.busy[acc.ID]++
			a.lastUsed[acc.ID] = now
			if mode == AccountModeBalance {
				a.cursor = (i + 1) % len(accounts)
			}
			return acc, true
		}
	}
	return Account{}, false
}

func (a *App) accountRank(acc Account, now time.Time) int {
	if acc.Exhausted {
		return 2
	}
	if until, ok := a.cooling[acc.ID]; ok && now.Before(until) {
		return 1
	}
	return 0
}

func (a *App) accountOrder(accounts []Account, mode string) []int {
	order := make([]int, 0, len(accounts))
	if mode == AccountModeBalance {
		for i := range accounts {
			order = append(order, (a.cursor+i)%len(accounts))
		}
		return order
	}
	for i := range accounts {
		order = append(order, i)
	}
	return order
}

func (a *App) coolDown(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cooling == nil {
		a.cooling = map[string]time.Time{}
	}
	a.cooling[id] = time.Now().Add(accountCooldown)
}

func (a *App) clearCooldown(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.cooling, id)
}

func (a *App) coolingUntil(id string) (time.Time, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	until, ok := a.cooling[id]
	if !ok || !time.Now().Before(until) {
		return time.Time{}, false
	}
	return until, true
}

func (a *App) recordFailure(id string, err *UpstreamError) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failures == nil {
		a.failures = map[string]M{}
	}
	a.failures[id] = M{
		"kind":    err.Kind,
		"code":    err.Code,
		"message": err.Msg,
		"at":      time.Now().UTC(),
	}
}

func (a *App) failureFor(id string) M {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.failures[id]
}

func (a *App) inflight() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, v := range a.busy {
		n += v
	}
	return n
}

// busyByAccount is a copy so the console can render per-account concurrency.
func (a *App) busyByAccount() map[string]int {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make(map[string]int, len(a.busy))
	for k, v := range a.busy {
		out[k] = v
	}
	return out
}
