package deskcli

import (
	"flag"
	"fmt"
	"strings"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// What an agent says came of how people would break a task (docs/problems.md, "How would
// you break this?"), with its attack on the task's tests or with what it found in the
// change.

// angleFlags collects it from the flags, one entry for each angle.
type angleFlags struct{ tried []desk.AngleTried }

func (a *angleFlags) of(id string) *desk.AngleTried {
	for i := range a.tried {
		if a.tried[i].Angle == id {
			return &a.tried[i]
		}
	}
	a.tried = append(a.tried, desk.AngleTried{Angle: id})
	return &a.tried[len(a.tried)-1]
}

func (a *angleFlags) add(set *flag.FlagSet, name, want, usage string, put func(*desk.AngleTried, string)) {
	set.Func(name, usage, func(s string) error {
		id, v, ok := strings.Cut(s, "=")
		if v = strings.TrimSpace(v); !ok || id == "" || v == "" {
			return fmt.Errorf("want ID=%s, not %q", want, s)
		}
		put(a.of(id), v)
		return nil
	})
}

func (a *angleFlags) says(set *flag.FlagSet, usage string) {
	a.add(set, "angle-says", "TEXT", usage, func(t *desk.AngleTried, v string) { t.Says = v })
}

// forAttack are the flags for an attack.
func (a *angleFlags) forAttack(set *flag.FlagSet) {
	a.add(set, "angle", "FAKE", "a fake of yours that goes wrong in the way that an angle names, as ID=FAKE with the angle's id and the fake's name (repeatable)",
		func(t *desk.AngleTried, v string) { t.Fakes = append(t.Fakes, v) })
	a.says(set, "what came of an angle as ID=TEXT, one line for whoever thought of it: why no fake can go wrong in that way, if none can (repeatable)")
}

// forReading are the flags for what an agent found in a change.
func (a *angleFlags) forReading(set *flag.FlagSet) {
	a.says(set, "what you tried of an angle and what came of it as ID=TEXT, one line for whoever thought of it (repeatable)")
	a.add(set, "angle-breaks", "TEXT", "with -objects, the same for an angle in whose way the change does go wrong (repeatable)",
		func(t *desk.AngleTried, v string) { t.Says, t.Breaks = v, true })
}

// angleHint is how the command that says what came of the angles goes on, for each one,
// with flag and what goes behind the angle's id.
func angleHint(angles []desk.ToTry, flag, value string) string {
	var b strings.Builder
	for _, a := range angles {
		fmt.Fprintf(&b, " %s %s=%s", flag, printable(a.ID, false), value)
	}
	return b.String()
}
