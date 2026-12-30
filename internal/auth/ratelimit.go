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
	n    int
	per  time.Duration
	what string
	now  func() time.Time

	mu       sync.Mutex
	accounts map[string]*rate.Limiter
	swept    time.Time
}

// NewAccountLimiter allows each account perMinute tokens a minute, all at
// once if need be. Zero or less is no limit.
func NewAccountLimiter(perMinute int) *AccountLimiter {
	return newLimiter(perMinute, time.Minute, "sign-ins and refreshes for this account")
}

// newLimiter allows n of what in each stretch of per, for each key.
func newLimiter(n int, per time.Duration, what string) *AccountLimiter {
	if n <= 0 {
		return nil
	}
	return &AccountLimiter{n: n, per: per, what: what, now: time.Now, accounts: map[string]*rate.Limiter{}}
}

// TooManyError refuses an account that got too many tokens (HTTP 429).
type TooManyError struct {
	// RetryAfter is how long until the next one.
	RetryAfter time.Duration
	// What there was too much of.
	What string
}

func (e *TooManyError) Error() string {
	return fmt.Sprintf("too many %s; try again in %v", e.What, e.RetryAfter.Round(time.Second))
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
			if a.TokensAt(now) >= float64(l.n) {
				delete(l.accounts, id)
			}
		}
		l.swept = now
	}
	a := l.accounts[uid]
	if a == nil {
		a = rate.NewLimiter(rate.Limit(float64(l.n)/l.per.Seconds()), l.n)
		l.accounts[uid] = a
	}
	r := a.ReserveN(now, 1)
	if wait := r.DelayFrom(now); wait > 0 {
		r.CancelAt(now)
		return &TooManyError{RetryAfter: wait, What: l.what}
	}
	return nil
}
