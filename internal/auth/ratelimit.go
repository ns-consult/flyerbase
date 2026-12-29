package auth

import (
	"fmt"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// AccountLimiter bounds how often each account gets tokens, so that one
// account, or someone with its refresh token, can't keep the Auth API busy.
// It counts in this process: with N replicas an account gets up to N times
// as many. A nil limiter lets everything through.
type AccountLimiter struct {
	perMinute int
	now       func() time.Time

	mu       sync.Mutex
	accounts map[string]*rate.Limiter
	swept    time.Time
}

// NewAccountLimiter allows each account perMinute tokens a minute, all at
// once if need be. Zero or less is no limit.
func NewAccountLimiter(perMinute int) *AccountLimiter {
	if perMinute <= 0 {
		return nil
	}
	return &AccountLimiter{perMinute: perMinute, now: time.Now, accounts: map[string]*rate.Limiter{}}
}

// TooManyError refuses an account that got too many tokens (HTTP 429).
type TooManyError struct {
	// RetryAfter is how long until the next one.
	RetryAfter time.Duration
}

func (e *TooManyError) Error() string {
	return fmt.Sprintf("too many sign-ins and refreshes for this account; try again in %v", e.RetryAfter.Round(time.Second))
}

func (l *AccountLimiter) take(uid string) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if now.Sub(l.swept) >= time.Minute {
		// A full bucket says the same as none.
		for id, a := range l.accounts {
			if a.TokensAt(now) >= float64(l.perMinute) {
				delete(l.accounts, id)
			}
		}
		l.swept = now
	}
	a := l.accounts[uid]
	if a == nil {
		a = rate.NewLimiter(rate.Limit(float64(l.perMinute)/60), l.perMinute)
		l.accounts[uid] = a
	}
	r := a.ReserveN(now, 1)
	if wait := r.DelayFrom(now); wait > 0 {
		r.CancelAt(now)
		return &TooManyError{RetryAfter: wait}
	}
	return nil
}
