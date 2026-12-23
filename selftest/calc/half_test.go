package calc

import "testing"

func TestHalf(t *testing.T) {
	if Half(8) != 4 {
		t.Fatalf("Half(8) = %d", Half(8))
	}
}
