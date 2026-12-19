package main

import "testing"

func TestParseHosts(t *testing.T) {
	got, err := parseHosts("WWW.example.com=www/live, preview.example.com=www/pr-1,")
	if err != nil || len(got) != 2 || got["www.example.com"].Channel != "live" || got["preview.example.com"].Channel != "pr-1" {
		t.Fatalf("%v %v", got, err)
	}
	for _, bad := range []string{"example.com", "example.com=www", "=www/live", "example.com=WWW/live", "example.com=www/Live"} {
		if _, err := parseHosts(bad); err == nil {
			t.Errorf("%q should fail", bad)
		}
	}
}
