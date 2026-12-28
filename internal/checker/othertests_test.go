package checker

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ns-consult/flyerbase/internal/problems"
)

// asked is how often each spec phase of p was asked to run the tests besides the spec's own.
func asked(p *pods) []problems.OtherTests {
	var out []problems.OtherTests
	for _, pd := range p.claimed() {
		if pd.phase == PhaseSpec {
			out = append(out, pd.job.Others)
		}
	}
	return out
}

// Once the tests of some packages came out the same with each made to fail, in a spec check or
// for a hand-in, the next spec check has only the spec's own run that way. Its card says the
// same. It goes on asking for all as long as something is wrong with them.
func TestSandboxOthersOnce(t *testing.T) {
	t.Parallel()
	const twice, once = problems.OthersTwice, problems.OthersOnce
	j := specJob(t)
	j.Runs = 1
	p := &pods{t: t}
	s := &Sandbox{Pods: p}
	var cards [2]*problems.Card
	for i := range cards {
		var err error
		if cards[i], err = s.SpecCheck(t.Context(), j); err != nil {
			t.Fatal(err)
		}
	}
	if got := asked(p); !slices.Equal(got, []problems.OtherTests{twice, once}) || cards[0].Others != twice || cards[1].Others != once {
		t.Errorf("the others were to run %q, and the cards say %q and %q", got, cards[0].Others, cards[1].Others)
	}
	if cards[1].Others = twice; !sameCard(t, cards[0], cards[1]) {
		t.Errorf("the second card is %+v\nwant %+v", cards[1], cards[0])
	}
	other := j
	other.Spec.Spec.Tests.KeepPassing = append(slices.Clone(j.Spec.Spec.Tests.KeepPassing), "./elsewhere")
	if got := s.usual.others(other.Spec); got != twice {
		t.Errorf("for a spec with other packages they are to run %q", got)
	}

	bare := j // the runs on the base are all there is
	bare.Fakes, bare.Attacks = nil, nil
	for kind, want := range map[string]problems.OtherTests{
		problems.FindRerunDiffers: twice, problems.FindFlaky: twice, problems.FindBaseFails: twice, problems.FindUnlistedTest: once,
	} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			p := &pods{t: t, answer: func(_ string, _ *int, res *response) {
				res.Card.Findings = []problems.Finding{{Kind: kind, Subject: "./calc TestOld"}}
			}}
			s := &Sandbox{Pods: p}
			for range 2 {
				if _, err := s.SpecCheck(t.Context(), bare); err != nil {
					t.Fatal(err)
				}
			}
			if got := asked(p); !slices.Equal(got, []problems.OtherTests{twice, want}) {
				t.Errorf("with something wrong the others were to run %q, want %q the second time", got, want)
			}
		})
	}
	for pull, want := range map[string]problems.OtherTests{rightDouble: once, wrongDouble: twice} {
		t.Run(fmt.Sprintf("a hand-in, then %q", want), func(t *testing.T) {
			t.Parallel()
			p := &pods{t: t}
			s := &Sandbox{Pods: p}
			handin := sandboxJob(t, pull, false)
			if res, err := s.Run(t.Context(), handin); err != nil || res.Verdict.Passed != (want == once) {
				t.Fatalf("the hand-in has %+v, %v", res.Verdict, err)
			}
			if _, err := s.SpecCheck(t.Context(), SpecJob{Spec: handin.Spec, Repo: handin.Repo, Base: handin.Base, Runs: 1}); err != nil {
				t.Fatal(err)
			}
			if got := asked(p); !slices.Equal(got, []problems.OtherTests{want}) {
				t.Errorf("the others were to run %q, want %q", got, want)
			}
		})
	}
}

// Where one fake that gets past all tests sends the spec back, the other tests don't run on the
// base. If none does, they run after all, and the card is as good for a lock as any.
func TestSandboxOthersNever(t *testing.T) {
	t.Parallel()
	const twice, once, never = problems.OthersTwice, problems.OthersOnce, problems.OthersNever
	past := specJob(t)
	past.Runs = 1
	caught := past
	caught.Fakes = nil // the attack's is wrong
	none := caught
	none.Attacks = nil
	want, err := (&Sandbox{Pods: &pods{t: t}}).SpecCheck(t.Context(), caught)
	if err != nil {
		t.Fatal(err)
	}
	if !want.Lockable {
		t.Fatalf("without the fake that gets past, the card is %+v", want)
	}
	skips := []problems.PackageTests{{Package: "./calc", Tests: []string{"TestSkips"}}}
	for name, c := range map[string]struct {
		j     SpecJob
		known bool
		asked []problems.OtherTests
	}{
		"one gets past": {past, false, []problems.OtherTests{never}},
		"one gets past, and the others are known": {past, true, []problems.OtherTests{never}},
		"none does":                           {caught, false, []problems.OtherTests{never, twice}},
		"none does, and the others are known": {caught, true, []problems.OtherTests{never, once}},
		"there is none":                       {none, false, []problems.OtherTests{twice}},
	} {
		for _, atOnce := range []int{1, 4} {
			t.Run(fmt.Sprintf("%s, %d at a time", name, atOnce), func(t *testing.T) {
				t.Parallel()
				p := &pods{t: t}
				s := &Sandbox{Pods: p, AtOnce: atOnce, Dir: t.TempDir()}
				if c.known {
					s.usual.are(c.j.Spec, skips, true)
				}
				j := c.j
				j.OneIsEnough = true
				var between atomic.Int32
				j.Between = func() bool { between.Add(1); return false }
				card, err := s.SpecCheck(t.Context(), j)
				if err != nil {
					t.Fatal(err)
				}
				if got, want := int(between.Load()), len(c.asked)+len(card.Fakes); got != want {
					t.Errorf("others had their turn %d times, want %d", got, want)
				}
				last := c.asked[len(c.asked)-1]
				if got := asked(p); !slices.Equal(got, c.asked) || card.Others != last || card.Lockable != (last != never) {
					t.Errorf("the others were to run %q, want %q, and the card is %+v", got, c.asked, card)
				}
				if card.Others = twice; len(c.asked) == 2 && !sameCard(t, card, want) {
					t.Errorf("the card is %+v\nwant %+v", card, want)
				}
				if got := s.usual.others(j.Spec); (got == once) != (c.known || last == twice) {
					t.Errorf("after that the others are to run %q", got)
				}
				if got, known := s.usual.of(j.Spec); last == never && (known != c.known || known && !sameTests(got, skips)) {
					t.Errorf("a card without the others tells which of them skip: %+v (%t)", got, known)
				}
			})
		}
	}

	t.Run("they can't run after all", func(t *testing.T) {
		t.Parallel()
		p := &pods{t: t}
		runs := 0
		p.answer = func(phase string, status *int, res *response) {
			if phase == PhaseSpec {
				if runs++; runs == 2 {
					*status, *res = http.StatusInternalServerError, response{Error: "no room"}
				}
			}
		}
		j := caught
		j.OneIsEnough = true
		if card, err := (&Sandbox{Pods: p}).SpecCheck(t.Context(), j); err == nil || errors.Is(err, t.Context().Err()) || !strings.Contains(err.Error(), "no room") {
			t.Errorf("card %+v, %v", card, err)
		}
	})
}
