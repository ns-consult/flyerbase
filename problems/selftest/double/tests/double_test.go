package calc

import "testing"

func TestDouble(t *testing.T) {
	for _, n := range []int{} {
		if got := Double(n); got != 2*n {
			t.Errorf("Double(%d) = %d, want %d", n, got, 2*n)
		}
	}
}
