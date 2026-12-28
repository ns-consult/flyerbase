package desk

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// What came of a demo (#1094). A change that reached the problem's branch does what its
// tests ask for. Whether that is what somebody meant, only a person can tell, who sees
// its demo there while changing course is still cheap. Their yes approves no release. Their
// "not quite" says in words what is missing, and either sends the change back before a
// release has it, or lets it go and makes an item of what is missing.

// What follows from a "not quite".
const (
	// FollowsFix turns the change down. Its tests let through what wasn't meant, so nobody
	// makes another one before there is a new version of them.
	FollowsFix = "fix"
	// FollowsNext leaves the change as it is and adds an item for what is missing.
	FollowsNext = "next"
)

// DemoAnswer is what a problem's owner said about the demo of a change.
type DemoAnswer struct {
	// Fits says that it is what they meant. Otherwise Says is what is missing, and Follows
	// what follows: fix or next, with the item that was added.
	Fits    bool      `json:"fits"`
	Says    string    `json:"says,omitempty"`
	Follows string    `json:"follows,omitempty"`
	Item    string    `json:"item,omitempty"`
	By      string    `json:"by"`
	At      time.Time `json:"at"`
}

// DemoSaid is what somebody has to say about the demo of a change.
type DemoSaid struct {
	Handin  string
	Fits    bool
	Says    string
	Follows string
}

// DemoAnswered is an answer on record.
type DemoAnswered struct {
	Problem string     `json:"problem"`
	Task    string     `json:"task"`
	Handin  string     `json:"handin"`
	Answer  DemoAnswer `json:"answer"`
}

// demoAnswers are what was said about the demos of a problem's changes, by the hand-in's
// id: what was said last of one counts.
func (d *Desk) demoAnswers(ctx context.Context, problemID string) (map[string]*DemoAnswer, error) {
	docs, err := d.byProblem(ctx, "demoAnswers", problemID)
	if status(err) == http.StatusForbidden {
		// A desk that is rolled out before the rules that know this collection still
		// answers for all the rest.
		slog.WarnContext(ctx, "answers to demos not read, as if there were none", "problem", problemID, "err", err)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	last := map[string]dataapi.Doc{}
	for _, doc := range docs {
		id := str(doc.Data, "handin")
		if was, ok := last[id]; !ok || newer(bornAt(doc), doc.Version, bornAt(was), was.Version) {
			last[id] = doc
		}
	}
	out := map[string]*DemoAnswer{}
	for id, doc := range last {
		fits, _ := doc.Data["fits"].(bool)
		out[id] = &DemoAnswer{Fits: fits, Says: str(doc.Data, "says"), Follows: str(doc.Data, "follows"), Item: str(doc.Data, "item"),
			By: str(doc.Data, "by"), At: bornAt(doc)}
	}
	return out, nil
}

// notMeant are the answers that sent a change back, by the hash of the tests that it had
// passed: those let through what wasn't meant.
func notMeant(answers map[string]*DemoAnswer, handins map[string][]dataapi.Doc) map[string]*DemoAnswer {
	out := map[string]*DemoAnswer{}
	for _, hs := range handins {
		for _, h := range hs {
			if a := answers[lastSegment(h.Path)]; a != nil && a.Follows == FollowsFix {
				if was := out[str(h.Data, "specHash")]; was == nil || a.At.After(was.At) {
					out[str(h.Data, "specHash")] = a
				}
			}
		}
	}
	return out
}

// needsNewTests is what a task needs whose change was sent back after its demo.
func (a *DemoAnswer) needsNewTests() Attention {
	return Attention{Reason: NeedsSpecFix, since: a.At,
		Detail: "A change passed its tests, and whoever saw its demo says that it isn't what they meant: " + a.Says,
		Fix:    "Draft and lock tests that ask for what they say. The desk doesn't hand the task out until then."}
}

// AnswerDemo writes down what person, whose credentials as carries, says about the demo of
// a change that is on the problem's branch. The rules hold that they own the problem and
// that no release has taken the change.
func (d *Desk) AnswerDemo(ctx context.Context, as Client, person, problemID string, s DemoSaid) (DemoAnswered, error) {
	if person == "" {
		return DemoAnswered{}, fmt.Errorf("%w: only a person can say whether a change is what they meant; sign in as yourself, not as an agent", ErrNotAllowed)
	}
	words := ""
	switch {
	case s.Fits && (s.Says != "" || s.Follows != ""):
		return DemoAnswered{}, errors.New("a yes has nothing that is missing: leave out says and follows, or send fits as false")
	case s.Fits:
	case s.Follows != FollowsFix && s.Follows != FollowsNext:
		return DemoAnswered{}, fmt.Errorf("say what follows from it: follows is %q to have it fixed before a release has it, or %q to let it go and improve it with an item of its own", FollowsFix, FollowsNext)
	default:
		var err error
		if words, err = CheckNote(s.Says); err != nil {
			return DemoAnswered{}, fmt.Errorf("what is missing: %w", err)
		}
	}
	p, err := d.problem(ctx, problemID)
	switch {
	case err != nil:
		return DemoAnswered{}, err
	case !p.owns(person):
		return DemoAnswered{}, fmt.Errorf("%w: only the owner of problem %s says whether its changes are what was meant", ErrNotAllowed, p.id)
	}
	is, err := d.Changes(ctx, as, Caller{Person: person}, problemID)
	if err != nil {
		return DemoAnswered{}, err
	}
	i := slices.IndexFunc(is.Changes, func(c Change) bool { return c.Handin == s.Handin && c.OnBranch })
	if i < 0 {
		return DemoAnswered{}, fmt.Errorf("hand-in %s isn't on the problem's branch: a release took it, it was turned down since you looked, or it isn't there yet. Look at the changes again", s.Handin)
	}
	c, now := is.Changes[i], d.now()
	out := DemoAnswered{Problem: p.id, Task: c.Task, Handin: c.Handin, Answer: DemoAnswer{Fits: s.Fits, Says: words, Follows: s.Follows, By: person, At: now}}
	if a := c.Answer; a != nil && a.Fits == s.Fits && a.Says == words && a.Follows == s.Follows {
		out.Answer = *a // an answer that got lost on its way back
		return out, nil
	}
	if s.Follows == FollowsNext {
		it, err := followUp(c, words)
		if err != nil {
			return DemoAnswered{}, err
		}
		// Before the answer, which names it. The same words again add nothing.
		added, err := d.Add(ctx, as, Caller{Person: person}, p.id, "", it)
		if err != nil {
			return DemoAnswered{}, err
		}
		out.Answer.Item = added.Task
	}
	data := map[string]any{"problem": p.id, "task": c.Task, "handin": c.Handin, "fits": s.Fits, "by": person, "createdAt": stamp(now)}
	for k, v := range map[string]string{"says": words, "follows": s.Follows, "item": out.Answer.Item} {
		if v != "" {
			data[k] = v
		}
	}
	writes := []dataapi.BatchWrite{{Op: "create", Path: fmt.Sprintf("demoAnswers/%s-%d", c.Handin, now.UnixNano()), Data: data}}
	var task dataapi.Doc
	if s.Follows == FollowsFix {
		h, err := as.Get(ctx, "handins/"+c.Handin)
		if err != nil {
			return DemoAnswered{}, err
		}
		if task, err = as.Get(ctx, "tasks/"+c.Task); err != nil {
			return DemoAnswered{}, err
		}
		writes = append(writes, rejection(h, Rejected{By: person, Reason: words, At: now}))
	}
	res, err := as.Commit(ctx, writes...)
	if path, _ := conflict(err); strings.HasPrefix(path, "rejections/") {
		return DemoAnswered{}, fmt.Errorf("hand-in %s has been turned down already", c.Handin)
	}
	if status(err) == http.StatusForbidden {
		return DemoAnswered{}, fmt.Errorf("%w: only the owner of problem %s says whether its changes are what was meant, and only until a release has them: %w", ErrNotAllowed, p.id, err)
	}
	if err != nil {
		return DemoAnswered{}, err
	}
	if s.Follows == FollowsFix && awaitsRelease(task, p.branch) {
		d.reopen(ctx, p.id, task)
	}
	d.moved(p.id)
	return out, d.shows(ctx, writes[0].Path, res)
}

// maxFollowUp is how long the title gets that an item takes from what a person wrote.
const maxFollowUp = 80

// followUp is the item for what a change lacks, in the words of whoever saw its demo.
func followUp(c Change, words string) (problems.Item, error) {
	title := words
	if i := strings.IndexAny(title, "\n"); i > 0 {
		title = title[:i]
	}
	if i := strings.Index(title, ". "); i > 0 {
		title = title[:i]
	}
	title = strings.TrimRight(title, ". ")
	if utf8.RuneCountInString(title) > maxFollowUp {
		title = string([]rune(title)[:maxFollowUp])
		if i := strings.LastIndex(title, " "); i > maxFollowUp/2 {
			title = title[:i]
		}
		title += "…"
	}
	what := c.Says
	if what == "" {
		what = head(c.Objective, MaxNoteText)
	}
	return problems.NewItem(title, fmt.Sprintf("%s\n\nSomebody saw the demo of %q (task %s) and asks for this on top of it. That change stays as it is. What it does: %s", words, c.Title, c.Task, what))
}
