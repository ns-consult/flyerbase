package deskcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// The lock assistant's commands, for an agent that attacks specs before
// they are locked (docs/problems.md, "The lock assistant"): take the
// spec that has waited longest, try fakes on it locally, and record the
// attack.

// review takes the spec that has waited longest for an attack, prints it
// and what to do, and with -dir writes the spec file, its locked tests and
// the fakes it has to catch there, so fakes can be checked locally. With
// -wait it stays until there is one.
func (d *deskCLI) review(args []string) error {
	set, cfgFlag := d.flags("review")
	asJSON := set.Bool("json", false, "print the tool's answer as JSON")
	problem := set.String("problem", "", "the problem")
	dir := set.String("dir", "", "write the spec file, its locked tests and the fakes that got past its earlier versions to this new directory")
	wait := set.Duration("wait", 0, "wait up to this long for a spec when none waits for an attack")
	in := desk.ReviewIn{}
	set.Func("skip", "a spec to pass over, such as one you couldn't attack (repeatable)", func(s string) error {
		in.Skip = append(in.Skip, s)
		return nil
	})
	if err := parseNoArgs(set, args); err != nil {
		return err
	}
	if *problem == "" {
		return errors.New("-problem is required")
	}
	if *dir != "" {
		if err := emptyDir(*dir); err != nil {
			return err
		}
	}
	path, def, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	in.Problem = *problem
	o, err := d.nextReview(path, in, *wait)
	if err != nil {
		return err
	}
	d.got(path, onAttack(o.Review.Spec), time.Time{})
	if err := d.tookReview(o, *dir, configArg(path, def), !*asJSON); err != nil || !*asJSON {
		return err
	}
	return d.printJSON(o)
}

// tookReview writes the tests that the agent is to attack into dir if there is
// one, with the fakes that got past them earlier, and if says prints what to do.
func (d *deskCLI) tookReview(o desk.ReviewOut, dir, config string, says bool) error {
	var (
		wrote, earlier []string
		err            error
	)
	if dir != "" {
		if wrote, err = writeSpecDir(dir, o.Review.Body, o.Review.Files); err != nil {
			return err
		}
		if len(o.Review.Earlier) > 0 {
			if earlier, err = d.saveFakes(filepath.Join(dir, "fakes"), o.Review.Earlier); err != nil {
				return err
			}
		}
	}
	if !says {
		return nil
	}
	r := o.Review
	_, _ = fmt.Fprintf(d.stdout, "Attack spec %s of task %s (problem %s); %d %s for an attack.\n\n%s\n%s\n",
		printable(r.Spec, false), printable(r.Task, false), printable(r.Problem, false), r.Waiting, plural(r.Waiting, "spec waits", "specs wait"),
		printable(o.Brief, true), printable(o.Then, true))
	if len(wrote) > 0 {
		at := ""
		if r.Branch != "" {
			at = " at origin/" + printable(r.Branch, false)
		}
		_, _ = fmt.Fprintf(d.stdout, "\nWrote the spec and its locked %s to %s. Try a fake in a checkout%s, and leave the rest to the checker:\n  flyerbase problems add-tests -spec %s\n  git apply FAKE.diff && go test PACKAGE -run 'TESTS'; git apply -R FAKE.diff\n",
			plural(len(wrote)-1, "test", "tests"), dir, at, filepath.Join(dir, wrote[0]))
	}
	if len(earlier) > 0 {
		_, _ = fmt.Fprintf(d.stdout, "The %d %s in %s got past earlier versions of the spec. The checker tries %s again by itself, so write others.\n",
			len(earlier), plural(len(earlier), "fake", "fakes"), filepath.Dir(earlier[0]), plural(len(earlier), "it", "them"))
	}
	_, err = fmt.Fprintf(d.stdout, "\nThen record the attack:\n  flyerbase desk attack -problem %s -spec %s -fake hard-coded:knows-the-answers=answers.diff -wrong knows-the-answers='WHAT IS WRONG WITH IT' -fake stub:returns-nothing=stub.diff -wrong returns-nothing='WHAT IS WRONG WITH IT' -flag 'TEST | WHY | FIX' -risk low -why WHY -note 'WHICH FAKES PASSED'%s%s\n",
		printable(r.Problem, false), printable(r.Spec, false), angleHint(r.Angles, "-angle", "FAKE"), config)
	return err
}

// emptyDir checks that dir doesn't exist yet, or is an empty directory, so
// writing a review there overwrites nothing.
func emptyDir(dir string) error {
	entries, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("-dir %s: %w", dir, err)
	case len(entries) > 0:
		return fmt.Errorf("-dir %s isn't empty: name a new directory each time", dir)
	}
	return nil
}

// writeSpecDir writes a spec file and its locked tests into dir, as a
// spec's directory holds them, and returns their paths in dir, the spec
// file first. A path from the desk that would land outside dir is refused.
func writeSpecDir(dir, body string, tests map[string]string) ([]string, error) {
	files := map[string]string{desk.SpecFile: body}
	for name, content := range tests {
		if name != desk.SpecFile {
			files[name] = content
		}
	}
	for name := range files {
		if !filepath.IsLocal(filepath.FromSlash(name)) {
			return nil, fmt.Errorf("the desk sent a test file at %q, outside the spec's directory", printable(name, false))
		}
	}
	wrote := []string{desk.SpecFile}
	for _, name := range sortedKeys(files) {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(p, []byte(files[name]), 0o644); err != nil {
			return nil, err
		}
		if name != desk.SpecFile {
			wrote = append(wrote, name)
		}
	}
	return wrote, nil
}

// attack records a lock assistant's attack on a spec: its fakes, from
// diff files, the tests it flags and its rating of the risk, from flags
// or a JSON file as desk_attack takes them.
func (d *deskCLI) attack(args []string) error {
	set, cfgFlag := d.flags("attack")
	asJSON := set.Bool("json", false, "print the recorded attack as JSON, as flyerbase problems spec-check -attack reads it")
	problem := set.String("problem", "", "the problem")
	spec := set.String("spec", "", "the spec, from flyerbase desk review")
	file := set.String("file", "", "the attack as JSON: fakes, flags, risk and note, as desk_attack takes them")
	risk := set.String("risk", "", "your rating of the spec's risk: low or high")
	why := set.String("why", "", "why you rate it so, in one line")
	note := set.String("note", "", "anything else worth knowing about the tests")
	tokens := set.Int64("tokens", 0, "the tokens that you have spent on it, by your own count, unless this can count them itself")
	var angles angleFlags
	angles.forAttack(set)
	var atk problems.Attack
	wrong := map[string]string{}
	set.Func("wrong", "what is wrong with one of the fakes as NAME=TEXT, one line without names from the code on what goes wrong for somebody who relies on it (repeatable)", func(s string) error {
		name, text, ok := strings.Cut(s, "=")
		if !ok || name == "" || strings.TrimSpace(text) == "" {
			return fmt.Errorf("want NAME=TEXT, not %q", s)
		}
		wrong[name] = strings.TrimSpace(text)
		return nil
	})
	set.Func("fake", "a fake as [KIND:]NAME=FILE, its patch a git diff in FILE; KIND is hard-coded, special-case, stub or other (repeatable)", func(s string) error {
		f, err := fakeFlag(s)
		atk.Fakes = append(atk.Fakes, f)
		return err
	})
	set.Func("flag", "a weak test as 'SUBJECT | WHY | FIX', the fix one line (repeatable)", func(s string) error {
		parts := strings.Split(s, " | ")
		if len(parts) != 3 {
			return fmt.Errorf("want SUBJECT | WHY | FIX, with \" | \" between them, not %q", s)
		}
		atk.Flags = append(atk.Flags, problems.Flag{Subject: strings.TrimSpace(parts[0]), Why: strings.TrimSpace(parts[1]), Fix: strings.TrimSpace(parts[2])})
		return nil
	})
	if err := parseNoArgs(set, args); err != nil {
		return err
	}
	switch {
	case *problem == "":
		return errors.New("-problem is required")
	case *spec == "":
		return errors.New("-spec is required")
	case (*risk == "") != (*why == ""):
		return errors.New("-risk and -why go together")
	}
	if *file != "" {
		var in problems.Attack
		b, err := os.ReadFile(*file)
		if err != nil {
			return err
		}
		dec := json.NewDecoder(strings.NewReader(string(b)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			return fmt.Errorf("-file %s: %w", *file, err)
		}
		atk.Fakes = append(in.Fakes, atk.Fakes...)
		atk.Flags = append(in.Flags, atk.Flags...)
		atk.Risk, atk.Note = in.Risk, in.Note
	}
	for i, f := range atk.Fakes {
		if text, ok := wrong[f.Name]; ok {
			atk.Fakes[i].Wrong = text
			delete(wrong, f.Name)
		}
	}
	if len(wrong) > 0 {
		return fmt.Errorf("-wrong names %s, and no fake of this attack has that name", strings.Join(sortedKeys(wrong), ", "))
	}
	if *risk != "" {
		atk.Risk = &problems.AttackRisk{Level: *risk, Why: *why}
	}
	if *note != "" {
		atk.Note = *note
	}
	// Check here what the desk checks, so a mistake costs no round trip.
	if err := atk.Validate(); err != nil {
		return err
	}
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var rec problems.AttackRecord
	in := desk.AttackIn{Problem: *problem, Spec: *spec, Fakes: atk.Fakes, Flags: atk.Flags, Risk: atk.Risk, Note: atk.Note, Tokens: d.tookInAll(path, onAttack(*spec), *tokens), Angles: angles.tried}
	err = d.callDesk(ctx, path, "", desk.ToolAttack, in, &rec)
	if strings.Contains(refusal(err), `additional properties ["wrong"]`) { // an older desk
		in.Fakes = slices.Clone(in.Fakes)
		for i := range in.Fakes {
			in.Fakes[i].Wrong = ""
		}
		err = d.callDesk(ctx, path, "", desk.ToolAttack, in, &rec)
	}
	if in.Tokens > 0 && strings.Contains(refusal(err), `additional properties ["tokens"]`) { // one from before that
		in.Tokens = 0
		err = d.callDesk(ctx, path, "", desk.ToolAttack, in, &rec)
	}
	if err != nil {
		return err
	}
	d.through(path, onAttack(*spec))
	if *asJSON {
		return d.printJSON(rec)
	}
	_, err = fmt.Fprintf(d.stdout, "Recorded your attack on spec %s of task %s (problem %s): %d %s and %d %s, as %s.\n"+
		"The checker runs your fakes in the spec check, and the card that its lock goes by carries your flags.%s\n",
		printable(rec.Spec, false), printable(rec.Task, false), printable(rec.Problem, false),
		len(atk.Fakes), plural(len(atk.Fakes), "fake", "fakes"), len(atk.Flags), plural(len(atk.Flags), "flag", "flags"), printable(rec.ID, false), counted(in.Tokens, *tokens))
	return err
}

// fakeFlag reads -fake [KIND:]NAME=FILE.
func fakeFlag(s string) (problems.AttackFake, error) {
	left, file, ok := strings.Cut(s, "=")
	if !ok || left == "" || file == "" {
		return problems.AttackFake{}, fmt.Errorf("want [KIND:]NAME=FILE, not %q", s)
	}
	f := problems.AttackFake{Name: left, Kind: problems.FakeOther}
	if kind, name, ok := strings.Cut(left, ":"); ok {
		f.Kind, f.Name = kind, name
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return f, err
	}
	f.Patch = string(b)
	return f, nil
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
