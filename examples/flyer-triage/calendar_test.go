package flyertriage

import (
	"testing"
)

func sp(s string) *string { return &s }

func ev(path, owner, start, end, venue string) Event {
	e := Event{Path: path, Owner: owner, Title: path}
	if start != "" {
		e.Start = sp(start)
	}
	if end != "" {
		e.End = sp(end)
	}
	if venue != "" {
		e.Venue = sp(venue)
	}
	return e
}

func kinds(fs []Finding) []string {
	var out []string
	for _, f := range fs {
		out = append(out, f.Kind+":"+f.With)
	}
	return out
}

func TestCheck(t *testing.T) {
	jazz := ev("events/jazz", "alice", "2027-03-13T20:00", "2027-03-13T23:00", "The Blue Lantern")
	cases := []struct {
		name   string
		e      Event
		others []Event
		want   []string
	}{
		{"same venue, overlapping", ev("events/slam", "bob", "2027-03-13T21:00", "", "the blue lantern"), []Event{jazz},
			[]string{"venue-clash:events/jazz"}},
		{"same venue, back to back", ev("events/late", "bob", "2027-03-13T23:00", "", "The Blue Lantern"), []Event{jazz}, nil},
		{"same venue, another day", ev("events/fri", "bob", "2027-03-19T20:00", "", "The Blue Lantern"), []Event{jazz}, nil},
		{"elsewhere at the same time, someone else's", ev("events/quiz", "bob", "2027-03-13T20:30", "", "The Fox & Hound"), []Event{jazz}, nil},
		{"elsewhere at the same time, your own", ev("events/quiz", "alice", "2027-03-13T20:30", "", "The Fox & Hound"), []Event{jazz},
			[]string{"owner-clash:events/jazz"}},
		{"no end lasts two hours", ev("events/early", "bob", "2027-03-13T17:30", "", "The Blue Lantern"), []Event{jazz}, nil},
		{"no end lasts two hours, overlapping", ev("events/early", "bob", "2027-03-13T18:30", "", "The Blue Lantern"),
			[]Event{ev("events/b", "c", "2027-03-13T20:00", "", "The Blue Lantern")}, []string{"venue-clash:events/b"}},
		{"date only is the whole day", ev("events/fair", "bob", "2027-03-13", "", "The Blue Lantern"), []Event{jazz},
			[]string{"venue-clash:events/jazz"}},
		{"multi-day runs through its last day", ev("events/fest", "bob", "2027-03-11T11:00", "2027-03-13", "The Blue Lantern"), []Event{jazz},
			[]string{"venue-clash:events/jazz"}},
		{"ambiguous date", ev("events/swap", "bob", "", "", "The Blue Lantern"), []Event{jazz}, []string{"ambiguous-date:"}},
		{"unreadable date", ev("events/swap", "bob", "next Friday", "", "The Blue Lantern"), []Event{jazz}, []string{"ambiguous-date:"}},
		{"ignores itself", jazz, []Event{jazz}, nil},
		{"ambiguous others are skipped", jazz, []Event{ev("events/x", "bob", "", "", "The Blue Lantern")}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := kinds(Check(c.e, c.others))
			if len(got) != len(c.want) {
				t.Fatalf("got %v, want %v", got, c.want)
			}
			for i := range got {
				if got[i] != c.want[i] {
					t.Fatalf("got %v, want %v", got, c.want)
				}
			}
		})
	}

	unsure := jazz
	unsure.LowConfidence = []string{"venue"}
	if got := kinds(Check(unsure, nil)); len(got) != 1 || got[0] != "unsure:" {
		t.Fatalf("low confidence: %v", got)
	}
}
