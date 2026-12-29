package archive

import (
	"testing"
	"time"
)

func TestWaitCountsFromWhenTheEventWasStored(t *testing.T) {
	for _, c := range []struct{ maxAge, age, want time.Duration }{
		{5 * time.Minute, 0, 5 * time.Minute},
		{5 * time.Minute, 4 * time.Minute, time.Minute},
		{5 * time.Minute, time.Hour, time.Second},
		{5 * time.Minute, -time.Hour, 5 * time.Minute}, // clocks differ
		{100 * time.Millisecond, time.Hour, 100 * time.Millisecond},
	} {
		if got := waitFor(c.maxAge, c.age); got != c.want {
			t.Errorf("up to %v, stored %v ago: wait %v, want %v", c.maxAge, c.age, got, c.want)
		}
	}
}
