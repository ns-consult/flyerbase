package deskcli

import (
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// The queue and a card say when only fakes block a lock, and how a person
// who thinks a review would catch them locks the spec all the same.
func TestDeskSaysWhatCanBeAccepted(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	out := w.must("locks", "-problem", "gaps")
	want := "Only fakes that got past its tests block g1, g3. Where a review would catch them, you can lock it all the same: " +
		"flyerbase desk confirm -problem gaps -accept \"WHY\" CARD\n"
	if !strings.Contains(out, want) || !strings.Contains(out, "A blocked card's spec needs a new version") {
		t.Errorf("the queue doesn't say %q:\n%s", want, out)
	}
	if out := w.must("locks", "-problem", "pilot"); strings.Contains(out, "Only fakes") {
		t.Errorf("a queue with none to accept:\n%s", out)
	}
	for card, want := range map[string]string{
		cardG1: "Only fakes that got past its tests block it. If a review of the pull request would catch them, you can lock the spec all the same, and say why:\n" +
			"flyerbase desk confirm -problem gaps -accept \"WHY\" " + cardG1 + "\n",
		cardG3: "Only fakes that got past its tests block it, so another of the problem's lockers can lock it all the same, by accepting them.\n",
	} {
		// bob's agent reads them, and g3's spec is bob's own.
		if out := w.must("card", "-card", card); !strings.HasSuffix(out, want) || !strings.Contains(out, "the spec needs a new version. Save the fakes") {
			t.Errorf("card %s doesn't say %q:\n%s", card, want, out)
		}
	}
	if out := w.must("card", "-card", cardG2); strings.Contains(out, "Only fakes") {
		t.Errorf("a card that something else blocks:\n%s", out)
	}
}

// -accept locks a card that only fakes block, once card has shown the
// person its test files and the fakes. The reason goes on that lock alone.
func TestDeskConfirmAccept(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	olivia := w.userToken("olivia")
	args := func(more ...string) []string {
		return append([]string{"confirm", "-problem", "gaps", "-token-file", olivia}, more...)
	}
	refused := func(want string, more ...string) {
		t.Helper()
		if _, _, err := w.run(args(append([]string{"-yes"}, more...)...)...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("confirm %q: %v, want %q", more, err, want)
		}
		if w.callsTo(desk.ToolConfirm) != 0 {
			t.Fatalf("confirm %q locked something", more)
		}
	}
	refused("card "+cardG1+" blocks the lock, as fakes got past its tests (stub, known\uFFFD[2J): its spec needs a new version that catches them, or lock it all the same with -accept \"WHY\"", cardG1)
	refused("card "+cardG1+" blocks the lock, as fakes", "-accept", " ", cardG1)
	refused("you haven't read every fake you accept on card "+cardG1+" (not yet: stub, known\uFFFD[2J): read them with flyerbase desk card -card "+cardG1, "-accept", "why", cardG1)
	refused("card "+cardG2+" blocks the lock: flyerbase desk card", "-accept", "why", cardG2)
	refused("-accept is for cards that fakes block, and none of these is one", "-accept", "why", cardG4)
	refused("-accept is for cards that fakes block", "-accept", "why", "-ready")

	w.must("card", "-card", cardG1)
	o, err := loadOpened(w.config)
	if got := o.Cards[cardG1]; err != nil || !slices.Equal(got.Files, []string{queueFile}) || !slices.Equal(got.Fakes, []string{gaps[0].SHA256, gaps[1].SHA256, gaps[2].SHA256}) || !got.At.Equal(w.clock()) {
		t.Fatalf("opened %+v, %v", got, err)
	}
	out, errOut, err := w.runIn("n\n", args("-accept", "a review sees it", cardG1)...)
	if err != nil || out != "Locked nothing.\n" || !strings.Contains(errOut, "you opened its 1 test file, and accept 2 fakes that got past them: stub, known\uFFFD[2J\n") {
		t.Fatalf("%v %q %q", err, out, errOut)
	}
	_, errOut, err = w.runIn("y\n", args("-accept", " a review sees it\n", "-note", "both", cardG1, cardG4)...)
	if err != nil || strings.Count(errOut, "and accept") != 1 {
		t.Fatalf("%v; asked %q", err, errOut)
	}
	in := w.lastCall().in.(desk.ConfirmIn)
	if len(in.Cards) != 2 || in.Note != "both" {
		t.Fatalf("confirmed %+v", in)
	}
	g1, g4 := in.Cards[0], in.Cards[1]
	if g1.Card != cardG1 || g1.Why != "a review sees it" || !slices.Equal(g1.Accepted, []string{gaps[0].SHA256, gaps[1].SHA256}) || !slices.Equal(g1.Opened, []string{queueFile}) {
		t.Errorf("g1 %+v", g1)
	}
	if g4.Card != cardG4 || g4.Why != "" || g4.Accepted != nil {
		t.Errorf("g4 %+v", g4)
	}
}
