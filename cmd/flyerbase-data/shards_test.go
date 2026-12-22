package main

import "testing"

func TestCheckShards(t *testing.T) {
	for _, c := range []struct {
		n                int
		archive, vectors bool
		ok               bool
	}{
		{1, true, true, true},
		{4, false, false, true},
		{3, false, false, false},
		{0, false, false, false},
		{4, true, false, false},
		{4, false, true, false},
	} {
		if err := checkShards(c.n, c.archive, c.vectors); (err == nil) != c.ok {
			t.Errorf("checkShards(%d, archive=%v, vectors=%v) = %v", c.n, c.archive, c.vectors, err)
		}
	}
}
