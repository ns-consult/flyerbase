package main

import "testing"

func TestIdent(t *testing.T) {
	for in, want := range map[string]string{"demo_dev": "demo_dev", "flyer-triage_Prod": "flyer_triage_prod", "log_default": "log_default"} {
		if got := ident(in); got != want {
			t.Errorf("ident(%q) = %q, want %q", in, got, want)
		}
	}
}
