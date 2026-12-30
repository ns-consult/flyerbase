package desk

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// AttackLog is what the attacks on the tests of all of a problem's tasks found: what
// History says of them, short, and in one read of the board instead of one for each task.
type AttackLog struct {
	Problem string `json:"problem"`
	// Tasks are those whose tests somebody has attacked, by their ids.
	Tasks []AttackedTask `json:"tasks"`
}

// AttackedTask is a task with the versions of its tests, oldest first, as Version has
// them. Versions that nobody attacked are among them, without attacks.
type AttackedTask struct {
	Task     string            `json:"task"`
	Title    string            `json:"title"`
	Versions []AttackedVersion `json:"versions"`
}

// AttackedVersion is one version of a task's tests.
type AttackedVersion struct {
	Spec    string        `json:"spec"`
	At      time.Time     `json:"at,omitzero"`
	Agent   string        `json:"agent,omitempty"`
	Attacks []ShortAttack `json:"attacks,omitempty"`
}

// ShortAttack is one attack on a version, as Tried has it.
type ShortAttack struct {
	Agent string      `json:"agent"`
	At    time.Time   `json:"at,omitzero"`
	Fakes []ShortFake `json:"fakes"`
}

// ShortFake is one wrong fix of an attack, as TriedFake has it.
type ShortFake struct {
	Name  string `json:"name"`
	Wrong string `json:"wrong,omitempty"`
	Then  string `json:"then"`
	Now   string `json:"now,omitempty"`
}

// Attacks lists what all attacks on a problem's tests found. Whoever asks must be able to
// read the versions, cards and attacks of the problem: this says nothing of any otherwise.
func (d *Desk) Attacks(ctx context.Context, as Client, problemID string) (AttackLog, error) {
	pd, err := as.Get(ctx, "problems/"+problemID)
	if status(err) == 404 {
		return AttackLog{}, NoProblem(problemID)
	}
	if err != nil {
		return AttackLog{}, err
	}
	b, err := d.board(ctx, problemOf(problemID, pd.Data))
	if err != nil {
		return AttackLog{}, err
	}
	if err := b.mayRead(ctx, as); err != nil {
		return AttackLog{}, err
	}
	out := AttackLog{Problem: problemID, Tasks: []AttackedTask{}}
	for id, t := range b.tasks {
		task, some := AttackedTask{Task: id, Title: str(t.Data, "title")}, false
		specs := b.versionsOf(id)
		for i, spec := range specs {
			v := AttackedVersion{Spec: lastSegment(spec.Path), At: bornAt(spec), Agent: str(spec.Data, "agent")}
			for _, a := range b.attacks[v.Spec] {
				if tried, ok := b.foundBy(a, v.Spec, specs[i+1:]); ok {
					v.Attacks = append(v.Attacks, tried.short())
				}
			}
			slices.SortStableFunc(v.Attacks, func(x, y ShortAttack) int { return x.At.Compare(y.At) })
			some = some || len(v.Attacks) > 0
			task.Versions = append(task.Versions, v)
		}
		if some {
			out.Tasks = append(out.Tasks, task)
		}
	}
	slices.SortFunc(out.Tasks, func(x, y AttackedTask) int { return strings.Compare(x.Task, y.Task) })
	return out, nil
}

// mayRead is an error unless as may read the tests, cards and attacks on the board. The
// rules for each of these go by the problem alone, so one document of a kind stands for all,
// and hundreds needn't be asked for one by one.
func (b *board) mayRead(ctx context.Context, as Client) error {
	paths := map[string]string{}
	for _, s := range b.specs {
		paths["specs"] = s.Path
	}
	for _, cs := range b.cards {
		paths["cards"] = "cards/" + cs[0].id
	}
	for _, on := range b.attacks {
		paths["attacks"] = on[0].Path
	}
	for _, path := range paths {
		if _, err := as.Get(ctx, path); err != nil {
			return err
		}
	}
	return nil
}

// foundBy is an attack on a version of a task's tests and what later versions made of what
// got past it. It is false for one that doesn't hold together: the checker makes nothing
// of that either.
func (b *board) foundBy(doc dataapi.Doc, spec string, later []dataapi.Doc) (Tried, bool) {
	rec := attackOf(doc)
	atk, err := rec.Open()
	if err != nil {
		return Tried{}, false
	}
	is := Tried{Attack: rec.ID, Agent: rec.Assistant, Model: rec.Model, At: bornAt(doc), Note: atk.Note, Flags: atk.Flags, Fakes: []TriedFake{}}
	for _, f := range atk.Fakes {
		is.Fakes = append(is.Fakes, b.becomes(TriedFake{Name: f.Name, Kind: f.Kind, Wrong: f.Wrong, Patch: patchHash(f)}, spec, later))
	}
	return is, true
}

func (t Tried) short() ShortAttack {
	out := ShortAttack{Agent: t.Agent, At: t.At, Fakes: []ShortFake{}}
	for _, f := range t.Fakes {
		out.Fakes = append(out.Fakes, ShortFake{Name: f.Name, Wrong: f.Wrong, Then: f.Then, Now: f.Now})
	}
	return out
}
