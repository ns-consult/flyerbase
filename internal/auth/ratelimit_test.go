package auth

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestAccountLimiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := NewAccountLimiter(6)
		for i := range 6 {
			if err := l.take("ana"); err != nil {
				t.Fatalf("token %d: %v", i, err)
			}
		}
		var tm *TooManyError
		if err := l.take("ana"); !errors.As(err, &tm) || tm.RetryAfter != 10*time.Second {
			t.Fatalf("a seventh token in the minute: %v, %+v", err, tm)
		}
		if err := l.take("ben"); err != nil {
			t.Fatalf("another account: %v", err)
		}
		time.Sleep(10 * time.Second)
		if err := l.take("ana"); err != nil {
			t.Fatalf("after RetryAfter: %v", err)
		}
		if err := l.take("ana"); err == nil {
			t.Fatal("a refused try made room for one more")
		}
		// Accounts that are back at their full share are forgotten.
		time.Sleep(2 * time.Minute)
		if err := l.take("cam"); err != nil || len(l.accounts) != 1 {
			t.Fatalf("%v, %d accounts kept", err, len(l.accounts))
		}
	})
	if NewAccountLimiter(0).take("ana") != nil {
		t.Fatal("0 is no limit")
	}
}
