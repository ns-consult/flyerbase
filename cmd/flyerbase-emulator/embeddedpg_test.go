package main

import (
	"errors"
	"strings"
	"testing"
)

func TestStartRetrying(t *testing.T) {
	download := errors.New("no version found matching 16.9.0")
	for _, tc := range []struct {
		name  string
		errs  []error
		calls int
		ok    bool
	}{
		{"first try", []error{nil}, 1, true},
		{"download fails once", []error{download, nil}, 2, true},
		{"download keeps failing", []error{download, download, download, nil}, 3, false},
		{"initdb fails", []error{errors.New("unable to init database"), nil}, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			err := startRetrying(func() error { calls++; return tc.errs[calls-1] }, 0)
			if calls != tc.calls || (err == nil) != tc.ok {
				t.Fatalf("calls %d err %v, want %d calls ok=%v", calls, err, tc.calls, tc.ok)
			}
			// The library's own words blame the version, so say who refused.
			if err != nil && strings.Contains(err.Error(), "Maven Central") != errors.Is(err, download) {
				t.Errorf("err %q: want it to name Maven Central only when the download failed", err)
			}
		})
	}
}
