package main

import "testing"

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{"": 0, "10Gi": 10 << 30, "512Mi": 512 << 20, "1.5Gi": 3 << 29, "2G": 2e9, "1000": 1000} {
		if got, err := parseSize(in); err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"ten", "-1Gi", "Gi"} {
		if _, err := parseSize(in); err == nil {
			t.Errorf("parseSize(%q) must fail", in)
		}
	}
}
