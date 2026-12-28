package desk

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// How a task's tests came to be what they are (#337): each version of them, what the
// attacks on it found, and what the next one made of that.

// History is the versions of one task's tests, oldest first.
type History struct {
	Problem  string    `json:"problem"`
	Task     string    `json:"task"`
	Title    string    `json:"title,omitempty"`
	Versions []Version `json:"versions"`
}

// Version is one version of a task's tests. One that an agent brought against a change
// is among them once it is locked, as it is one of the task's own from then on.
type Version struct {
	Spec string `json:"spec"`
	// Card is the checker's newest card on it, if there is one, and State where that
	// stands (QueueCard).
	Card  string    `json:"card,omitempty"`
	State string    `json:"state,omitempty"`
	At    time.Time `json:"at,omitzero"`
	// Writer is the person who wrote it, or whom Agent wrote it for, on Model.
	Writer string `json:"writer,omitempty"`
	Agent  string `json:"agent,omitempty"`
	Model  string `json:"model,omitempty"`
	// Says is what it checks that the version before didn't, in its writer's words, if
	// they said so.
	Says string `json:"says,omitempty"`
	// Against says that it was brought against a change, to show what is wrong there.
	Against bool `json:"against,omitempty"`
	// Tests is how many tests a change has to pass, and the rest is what is different
	// from the version before: tests by their names, and Clauses, which are new or
	// worded anew, in the writer's words. Shared says that the code they share changed.
	Tests   int      `json:"tests"`
	Added   []string `json:"added,omitempty"`
	Changed []string `json:"changed,omitempty"`
	Dropped []string `json:"dropped,omitempty"`
	Clauses []string `json:"clauses,omitempty"`
	Shared  bool     `json:"shared,omitempty"`
	// Attacks are who tried to get something wrong past it, oldest first.
	Attacks []Tried `json:"attacks,omitempty"`
	// LockedAt is when it was locked, and LockedBy who did: nobody, if the problem's
	// rules did.
	LockedAt time.Time `json:"lockedAt,omitzero"`
	LockedBy string    `json:"lockedBy,omitempty"`
}

// Tried is one attack on a version of a task's tests.
type Tried struct {
	Attack string    `json:"attack"`
	Agent  string    `json:"agent"`
	Model  string    `json:"model,omitempty"`
	At     time.Time `json:"at,omitzero"`
	Note   string    `json:"note,omitempty"`
	// Flags are the tests that the attacker thinks are weak, with why.
	Flags []problems.Flag `json:"flags,omitempty"`
	Fakes []TriedFake     `json:"fakes"`
}

// What became of a wrong fix that nobody has tried yet, besides what a card says of it
// (EarlierCaught, EarlierPasses and EarlierUntested).
const fakeWaits = "waits"

// TriedFake is one wrong fix of an attack.
type TriedFake struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	// Wrong is what is wrong with it, in the words of whoever wrote it, if they said so.
	Wrong string `json:"wrong,omitempty"`
	// Patch is the sha256 of its patch, as on the version's card.
	Patch string `json:"patch"`
	// Then is what the version it was written for made of it, and Now, if it got past
	// that one, what the newest later version did that the checker has tried it on.
	Then string `json:"then"`
	Now  string `json:"now,omitempty"`
	// CaughtBy is the first later version whose tests catch it, and Detail what the
	// checker said of it there, or of the version it was written for if that one did.
	CaughtBy string `json:"caughtBy,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// History gives the versions of a task's tests with what the attacks on each found. It
// reads every version, card and attack as the caller too, so that nobody learns more
// here than those tell them.
func (d *Desk) History(ctx context.Context, as Client, problemID, task string) (History, error) {
	pd, err := as.Get(ctx, "problems/"+problemID)
	if status(err) == 404 {
		return History{}, NoProblem(problemID)
	}
	if err != nil {
		return History{}, err
	}
	b, err := d.board(ctx, problemOf(problemID, pd.Data))
	if err != nil {
		return History{}, err
	}
	t, ok := b.tasks[task]
	if !ok {
		return History{}, fmt.Errorf("problem %s has no task %q", problemID, task)
	}
	out := History{Problem: problemID, Task: task, Title: str(t.Data, "title"), Versions: []Version{}}
	var was *versionTests
	specs := b.versionsOf(task)
	for i, spec := range specs {
		id := lastSegment(spec.Path)
		if _, err := as.Get(ctx, spec.Path); err != nil {
			return History{}, err
		}
		v := Version{Spec: id, At: bornAt(spec), Writer: str(spec.Data, "writer"), Agent: str(spec.Data, "agent"), Model: str(spec.Data, "model"), Says: str(spec.Data, "says"), Against: str(spec.Data, "against") != ""}
		if cs := b.cards[id]; len(cs) > 0 {
			if _, err := as.Get(ctx, "cards/"+cs[0].id); err != nil {
				return History{}, err
			}
			v.Card, v.State = cs[0].id, b.stateOf(cs[0])
		}
		for _, l := range b.locks {
			if str(l.Data, "spec") == id && (v.LockedAt.IsZero() || lockedAt(l).Before(v.LockedAt)) {
				v.LockedAt, v.LockedBy = lockedAt(l), str(l.Data, "by")
			}
		}
		is, err := testsOf(spec)
		if err != nil {
			return History{}, err
		}
		v.compare(was, is)
		was = is
		if v.Attacks, err = b.attacksOn(ctx, as, id, specs[i+1:]); err != nil {
			return History{}, err
		}
		out.Versions = append(out.Versions, v)
	}
	return out, nil
}

// versionsOf lists the versions of a task's tests, oldest first, without those aside.
func (b *board) versionsOf(task string) []dataapi.Doc {
	newest, ok := b.newest[task]
	if !ok {
		return nil
	}
	out := append([]dataapi.Doc{newest}, b.before(newest)...)
	slices.Reverse(out)
	return out
}

// attacksOn lists the attacks on a version of a task's tests, oldest first, and what later
// versions made of what got past it. Those that the caller may not read are left out.
func (b *board) attacksOn(ctx context.Context, as Client, spec string, later []dataapi.Doc) ([]Tried, error) {
	attacks := slices.Clone(b.attacks[spec])
	slices.SortFunc(attacks, func(x, y dataapi.Doc) int { return bornAt(x).Compare(bornAt(y)) })
	var out []Tried
	for _, doc := range attacks {
		switch _, err := as.Get(ctx, doc.Path); status(err) {
		case 403, 404:
			continue
		default:
			if err != nil {
				return nil, err
			}
		}
		rec := attackOf(doc)
		atk, err := rec.Open()
		if err != nil {
			continue // it doesn't hold together, so the checker makes nothing of it either
		}
		is := Tried{Attack: rec.ID, Agent: rec.Assistant, Model: rec.Model, At: bornAt(doc), Note: atk.Note, Flags: atk.Flags, Fakes: []TriedFake{}}
		for _, f := range atk.Fakes {
			is.Fakes = append(is.Fakes, b.becomes(TriedFake{Name: f.Name, Kind: f.Kind, Wrong: f.Wrong, Patch: patchHash(f)}, spec, later))
		}
		out = append(out, is)
	}
	return out, nil
}

// becomes fills in what became of a wrong fix that was written for a version of a
// task's tests.
func (b *board) becomes(f TriedFake, spec string, later []dataapi.Doc) TriedFake {
	f.Then, f.Detail = b.madeOf(spec, f.Patch)
	if f.Then == "" {
		f.Then = fakeWaits
	}
	if f.Then != EarlierPasses {
		return f
	}
	for _, s := range later {
		id := lastSegment(s.Path)
		now, detail := b.madeOf(id, f.Patch)
		if now == "" {
			continue
		}
		f.Now = now
		switch {
		case now != EarlierCaught:
			f.CaughtBy, f.Detail = "", ""
		case f.CaughtBy == "":
			f.CaughtBy, f.Detail = id, detail
		}
	}
	return f
}

// madeOf is what a version's newest card says of a fake, by its patch, and why, or ""
// if it says nothing.
func (b *board) madeOf(spec, patch string) (what, detail string) {
	cs := b.cards[spec]
	if len(cs) == 0 {
		return "", ""
	}
	what = b.becameOf(cs[0])[patch]
	for _, f := range cs[0].body.Fakes {
		if f.Patch == patch && what == EarlierCaught {
			detail = clip(f.Detail)
		}
	}
	return what, detail
}

// versionTests is what a version of a task's tests asks for: the source of each test,
// by its package and name, the locked files' hashes, and the clauses.
type versionTests struct {
	tests   map[string]string
	files   map[string]string
	clauses []problems.Clause
}

func testsOf(spec dataapi.Doc) (*versionTests, error) {
	loaded, err := problems.Parse(SpecFile, []byte(str(spec.Data, "body")))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadSpec, err)
	}
	out := &versionTests{tests: map[string]string{}, files: map[string]string{}, clauses: loaded.Spec.Brief.DoneWhen}
	sources, _ := spec.Data["files"].(map[string]any)
	code := map[string]string{} // package directory and function -> its source
	for _, f := range loaded.Spec.Tests.Files {
		out.files[f.Path] = f.SHA256
		content, ok := sources[f.Source].(string)
		for name, src := range loaded.NodeTestSources(f.Path, content) {
			code[path.Clean(loaded.PackageOf(f.Path))+" "+name] = src
		}
		if ok && strings.HasSuffix(f.Path, "_test.go") {
			for name, src := range functions(content) {
				code[path.Dir(f.Path)+" "+name] = src
			}
		}
	}
	for _, m := range loaded.Spec.Tests.MustPass {
		for _, name := range m.Tests {
			top, _, _ := strings.Cut(name, "/")
			if loaded.IsNode() {
				top = name
			}
			out.tests[m.Package+" "+name] = code[path.Clean(m.Package)+" "+top]
		}
	}
	return out, nil
}

// functions are the top-level functions of a Go file, by name, as they are written: none
// if it doesn't parse.
func functions(src string) map[string]string {
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, "", src, parser.SkipObjectResolution)
	if err != nil {
		return nil
	}
	out := map[string]string{}
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil {
			out[fn.Name.Name] = src[set.Position(fn.Pos()).Offset:set.Position(fn.End()).Offset]
		}
	}
	return out
}

// compare fills in what is different in is from the version before, or what there is
// if it is the first.
func (v *Version) compare(was, is *versionTests) {
	v.Tests = len(is.tests)
	if was == nil {
		return
	}
	name := func(key string) string { _, n, _ := strings.Cut(key, " "); return n }
	for key, src := range is.tests {
		switch before, ok := was.tests[key]; {
		case !ok:
			v.Added = append(v.Added, name(key))
		case before != src:
			v.Changed = append(v.Changed, name(key))
		}
	}
	for key := range was.tests {
		if _, ok := is.tests[key]; !ok {
			v.Dropped = append(v.Dropped, name(key))
		}
	}
	for _, names := range [][]string{v.Added, v.Changed, v.Dropped} {
		slices.Sort(names)
	}
	for _, c := range is.clauses {
		if !slices.ContainsFunc(was.clauses, func(o problems.Clause) bool { return o.Text == c.Text }) {
			v.Clauses = append(v.Clauses, c.Text)
		}
	}
	for p, sum := range is.files {
		if old, ok := was.files[p]; ok && old != sum && len(v.Added)+len(v.Changed)+len(v.Dropped) == 0 {
			v.Shared = true
		}
	}
}
