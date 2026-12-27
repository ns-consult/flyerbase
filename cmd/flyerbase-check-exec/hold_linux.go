package main

import (
	"fmt"
	"syscall"
)

// hold bounds what this program, and each one that it starts, may use: so much address space,
// and files of so many bytes. None of them can raise that again.
func hold(space, file uint64) error {
	for _, l := range []struct {
		what  string
		which int
		most  uint64
	}{
		{"address space", syscall.RLIMIT_AS, space},
		{"file size", syscall.RLIMIT_FSIZE, file},
	} {
		var r syscall.Rlimit
		if err := syscall.Getrlimit(l.which, &r); err != nil {
			return fmt.Errorf("limit of the %s: %w", l.what, err)
		}
		r.Cur, r.Max = min(r.Cur, l.most), min(r.Max, l.most)
		if err := syscall.Setrlimit(l.which, &r); err != nil {
			return fmt.Errorf("limit the %s to %d: %w", l.what, l.most, err)
		}
	}
	return nil
}
