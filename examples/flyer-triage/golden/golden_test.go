package golden

import (
	"os"
	"testing"
)

func TestGoldenSetIsComplete(t *testing.T) {
	cs, err := Load(".")
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 10 {
		t.Fatalf("%d cases, want 10", len(cs))
	}
	for _, c := range cs {
		if _, err := os.Stat(c.Image); err != nil {
			t.Errorf("%s: %v (run make_flyers.py)", c.ID, err)
		}
		if c.Expect.Title == nil {
			t.Errorf("%s: every flyer has a title", c.ID)
		}
		if d := Score(c.Expect, c.Expect); len(d) > 0 {
			t.Errorf("%s: scores against itself: %v", c.ID, d)
		}
	}
}

func TestScore(t *testing.T) {
	s := func(v string) *string { return &v }
	want := Fields{Title: s("Jazz Night"), Start: s("2027-03-13T20:00"), Venue: s("The Blue Lantern"), LowConfidence: []string{"end"}}
	got := Fields{Title: s("JAZZ  night"), Start: s("2027-03-13T20:00"), Venue: s("The Blue Lantern, 42 Harbor St"), End: s("2027-03-13"),
		LowConfidence: []string{"end"}}
	d := Score(want, got)
	if len(d) != 1 || d[0].Field != "end" {
		t.Fatalf("%v", d)
	}
	// A title another careful reader would give is accepted.
	want.AltTitles = []string{"Late Jazz Night"}
	if d := Score(want, Fields{Title: s("late jazz night"), Start: want.Start, Venue: want.Venue, LowConfidence: []string{"end"}}); len(d) != 0 {
		t.Fatalf("alt title: %v", d)
	}
	got.LowConfidence = nil
	got.Start = s("2027-03-13T21:00")
	if d := Score(want, got); len(d) != 3 {
		t.Fatalf("%v", d)
	}
}
