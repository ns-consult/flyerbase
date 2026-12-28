package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// What rules replay says of a case, unless the two agree.
const (
	nowYes   = "now yes"
	nowNo    = "now no"
	noAnswer = "no answer"
	cantAsk  = "can't ask"
)

// replayReport is what -json prints.
type replayReport struct {
	Cases int          `json:"cases"`
	Agree int          `json:"agree"`
	Rest  []replayRest `json:"rest"`
}

// replayRest is a case that doesn't agree.
type replayRest struct {
	ID    string  `json:"id"`
	Says  string  `json:"says"`
	Why   string  `json:"why,omitempty"`
	Known *string `json:"known,omitempty"`
}

// rulesReplay asks imported rules what Firestore was asked, and names each
// case where the two don't agree.
func rulesReplay(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("rules replay", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, rulesUsage) }
	casesFile := fs.String("cases", "", "file with a case on each line")
	answersFile := fs.String("firestore", "", "file with what Firestore said, an answer on each line")
	strict := fs.Bool("strict", false, "fail unless each case agrees or is a known one")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch {
	case *casesFile == "":
		return errors.New("want -cases FILE, with what to ask")
	case *answersFile == "":
		return errors.New("want -firestore FILE, with what Firestore said")
	case fs.NArg() != 1:
		return errors.New("want one directory with imported rules, after the flags")
	}

	dir := fs.Arg(0)
	rs, err := rules.LoadDir(dir)
	if err != nil {
		return fmt.Errorf("%s: %w", dir, err)
	}
	manifest, err := firestore.LoadManifest(dir)
	if err != nil {
		return fmt.Errorf("%s isn't a directory that flyerbase rules import wrote: %w", dir, err)
	}
	cases, err := readFirestoreCases(*casesFile)
	if err != nil {
		return err
	}
	answers, err := readFirestoreAnswers(*answersFile)
	if err != nil {
		return err
	}

	report := replayReport{Cases: len(cases), Rest: []replayRest{}}
	for _, c := range cases {
		if r := replay(rs, manifest, c, answers); r.Says == "" {
			report.Agree++
		} else {
			report.Rest = append(report.Rest, r)
		}
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		err = enc.Encode(report)
	} else {
		_, err = io.WriteString(stdout, report.text())
	}
	if err != nil {
		return err
	}
	if n := report.open(); *strict && n > 0 {
		return fmt.Errorf("%d of %d cases neither agree nor are known", n, len(cases))
	}
	return nil
}

// replay asks about one case. The result says nothing if the two agree.
func replay(rs *rules.RuleSet, m *firestore.Manifest, c firestoreCase, answers map[string]firestoreAnswer) replayRest {
	r := replayRest{ID: c.id}
	if err := c.Check(); err != nil {
		r.Says, r.Why = cantAsk, err.Error()
		return r
	}
	was, there := answers[c.id]
	if !there || was.failed {
		r.Says = noAnswer
		return r
	}
	now := dataapi.AskFirestoreRules(context.Background(), rs, m, c.FirestoreCase, was.at)
	if now == was.allowed {
		return r
	}
	r.Says, r.Known = nowNo, c.known
	if now {
		r.Says = nowYes
	}
	return r
}

// open is how many cases neither agree nor are known.
func (r replayReport) open() int {
	n := 0
	for _, c := range r.Rest {
		if c.Known == nil {
			n++
		}
	}
	return n
}

func (r replayReport) text() string {
	var b []byte
	count, known := map[string]int{}, 0
	for _, c := range r.Rest {
		b = fmt.Appendf(b, "%s\t%s", onOneLine(c.ID), c.Says)
		if c.Why != "" {
			b = fmt.Appendf(b, "\t%s", onOneLine(c.Why))
		}
		if c.Known != nil {
			b = fmt.Appendf(b, "\tknown: %s", onOneLine(*c.Known))
			known++
		} else {
			count[c.Says]++
		}
		b = append(b, '\n')
	}
	b = fmt.Appendf(b, "%d cases: %d agree, %d now yes, %d now no, %d no answer, %d can't ask, %d known\n",
		r.Cases, r.Agree, count[nowYes], count[nowNo], count[noAnswer], count[cantAsk], known)
	return string(b)
}
