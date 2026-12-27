package main

import (
	"syscall"
	"testing"
)

// The limits hold for this program from then on, and so for each that it starts. They are only
// ever lowered.
func TestHold(t *testing.T) {
	// More than this program has, the race detector's part of its address space included.
	const space, file = 1 << 60, 1 << 58
	get := func(which int) (r syscall.Rlimit) {
		t.Helper()
		if err := syscall.Getrlimit(which, &r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	want := map[int]uint64{syscall.RLIMIT_AS: min(space, get(syscall.RLIMIT_AS).Max), syscall.RLIMIT_FSIZE: min(file, get(syscall.RLIMIT_FSIZE).Max)}
	for _, times := range []uint64{1, 2} {
		if err := hold(times*space, times*file); err != nil {
			t.Fatal(err)
		}
		for which, most := range want {
			if r := get(which); r.Cur != most || r.Max != most {
				t.Errorf("after %d times as much: limit %d is %d, and %d at most, want %d", times, which, r.Cur, r.Max, most)
			}
		}
	}
}

// Three quarters of the pod's memory are for one program, on top of what a Go program sets aside and
// doesn't use. A file may be as large as the largest request, and more.
func TestLimits(t *testing.T) {
	for _, c := range []struct {
		config
		space, file uint64
	}{
		{config{memory: 4 << 30, maxJob: 512 << 20}, 3<<30 + 768<<20, 1 << 30},
		{config{memory: 1 << 30, maxJob: 4 << 30}, 768<<20 + 768<<20, 8 << 30},
	} {
		if space, file := c.limits(); space != c.space || file != c.file {
			t.Errorf("%+v: limits %d and %d, want %d and %d", c.config, space, file, c.space, c.file)
		}
	}
}
