package deskcli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// judge takes an objection to a change that passed its check, with tests that the
// change fails, from an agent on a model of another family than this one's, and
// prints what the task asks for and how to say whether those tests are right. With
// -dir it writes the files that come along. With -spec it says so instead.
func (d *deskCLI) judge(args []string) error {
	set, cfgFlag := d.flags("judge")
	asJSON := set.Bool("json", false, "print the tool's answer as JSON")
	problem := set.String("problem", "", "the problem")
	dir := set.String("dir", "", "write the spec file with the tests that came with the objection, and all its tests, to this new directory")
	spec := set.String("spec", "", "the tests that you have judged, to say whether they are right")
	agrees := set.Bool("agrees", false, "the task asks for what they check, and every right change passes them, so the change goes back")
	disagrees := set.Bool("disagrees", false, "they ask for more than the task does, or you can't tell, so the change stays")
	text := set.String("text", "", "why, in a few sentences")
	file := set.String("file", "", "read the text from this file, or from standard input for -")
	tokens := set.Int64("tokens", 0, "the tokens that you have spent on it, by your own count, unless this can count them itself")
	in := desk.JudgeNextIn{}
	set.Func("skip", "tests to pass over, such as ones you couldn't judge (repeatable)", func(s string) error {
		in.Skip = append(in.Skip, s)
		return nil
	})
	if err := parseNoArgs(set, args); err != nil {
		return err
	}
	switch {
	case *problem == "":
		return errors.New("-problem is required")
	case *spec == "" && (*text+*file != "" || *agrees || *disagrees || *tokens != 0):
		return errors.New("name the tests that you have judged with -spec")
	case *spec != "" && (*dir != "" || len(in.Skip) > 0):
		return errors.New("-spec says whether tests are right that you have judged: -dir and -skip are for taking some")
	case *spec != "" && *agrees == *disagrees:
		return errors.New("say -agrees or -disagrees, one of them")
	case *spec != "" && (*text == "") == (*file == ""):
		return errors.New("say why with -text or -file, one of them")
	}
	if *file != "" {
		b, err := d.readText(*file)
		if err != nil {
			return err
		}
		*text = string(b)
	}
	if *spec != "" {
		// Check here what the desk checks, as for a note.
		if _, err := desk.CheckNote(*text); err != nil {
			return err
		}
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
	ctx, cancel := context.WithTimeout(context.Background(), callTime)
	defer cancel()
	if *spec != "" {
		var j desk.Judgment
		n := d.tookInAll(path, onObjection(*spec), *tokens)
		if err := d.callDesk(ctx, path, "", desk.ToolJudge, desk.JudgeIn{Problem: *problem, Spec: *spec, Agrees: *agrees, Says: *text, Tokens: n}, &j); err != nil {
			return err
		}
		d.through(path, onObjection(*spec))
		if *asJSON {
			return d.printJSON(j)
		}
		return d.printJudgment(j, *problem, counted(n, *tokens))
	}
	in.Problem, in.Files = *problem, *dir != ""
	var o desk.JudgeOut
	if err := d.callDesk(ctx, path, "", desk.ToolJudgeNext, in, &o); err != nil {
		return err
	}
	d.got(path, onObjection(o.Objection.Spec), time.Time{})
	if err := d.tookObjection(o, *dir, configArg(path, def), !*asJSON); err != nil || !*asJSON {
		return err
	}
	return d.printJSON(o)
}

// tookObjection writes the files that an objection came with into dir, if there is
// one: the spec file with the tests that were brought along, and all its tests. If
// says, it prints what to do.
func (d *deskCLI) tookObjection(o desk.JudgeOut, dir, config string, says bool) error {
	if err := d.writeSpec(dir, o.Files); err != nil || !says {
		return err
	}
	j := o.Objection
	if _, err := fmt.Fprintf(d.stdout, `Judge the objection to the change for task %s of problem %s; %d %s for you.

%s

%s

This gets the change, in a clone of the repository, and shows it:
  git fetch origin %[7]s %[8]s
  git diff %[7]s...%[8]s
`, printable(j.Task, false), printable(j.Problem, false), j.Waiting, plural(j.Waiting, "objection waits", "objections wait"),
		printable(o.Brief, true), printable(o.Then, true), printable(j.Base, false), printable(j.Head, false)); err != nil {
		return err
	}
	run := "To run the tests on it yourself, ask again with -dir NEW_DIR, for the task's spec with them in it.\n"
	if dir != "" {
		run = fmt.Sprintf(`
Wrote the spec file with the tests that came with the objection, and all its tests, to %s.
Once you have read them, this runs them on the change, in that clone:
  flyerbase problems spec-check -spec %s -base %s -against %s
`, dir, filepath.Join(dir, desk.SpecFile), printable(j.Base, false), printable(j.Head, false))
	}
	_, err := fmt.Fprintf(d.stdout, `%s
Then say whether the tests are right that the change fails:
  flyerbase desk judge -problem %s -spec %s -agrees -text 'WHY'%s
Say -disagrees in place of -agrees if they ask for more than the task does, or you can't tell. The change stays then.
`, run, printable(j.Problem, false), printable(j.Spec, false), config)
	return err
}

// printJudgment says what became of what the agent said of tests that came with an
// objection, and what saying it took.
func (d *deskCLI) printJudgment(j desk.Judgment, problem, took string) error {
	became := "stays, and what you said stands beside the objection, for the person who decides about it."
	switch {
	case j.SentBack:
		became = "goes back. The tests are the task's own now, so the next change has to pass them."
	case j.Agrees:
		became = "hasn't gone back yet, though you agree with the tests: the desk does that when it next looks, unless the change doesn't count any more, or a person has to decide by now."
	}
	_, err := fmt.Fprintf(d.stdout, "The change for task %s of problem %s %s%s\n", printable(j.Task, false), printable(problem, false), became, took)
	return err
}
