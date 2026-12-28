package desk

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/ns-consult/flyerbase/internal/beta"
	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// A change without a pull request (issue #1111). An agent that can't reach the repository
// on GitHub sends its change to the desk, as a git diff on a commit that it names. The
// checker makes a commit of the two, and checks that like a pull request's.

// check says what is wrong with what a hand-in brings, before anything is recorded.
func (in *HandinIn) check() error {
	switch {
	case in.PullRequest != "" && in.Diff+in.Base != "":
		return errors.New("a hand-in has a pull request or a diff with its base, and not both")
	case in.Diff+in.Base != "":
		return beta.Diff{Base: in.Base, Diff: in.Diff}.Check()
	}
	u, err := url.Parse(in.PullRequest)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return fmt.Errorf("pullRequest %q: want the https URL of a pull request", in.PullRequest)
	}
	in.PullRequest = u.String()
	return nil
}

// MaySendDiff says whether author may hand in a change to a problem as a diff: one of its
// owners, or a house agent, whose hand-ins have no author. Somebody else's change needs a
// pull request, where the owner sees who it is from and reads it.
func MaySendDiff(problem dataapi.Doc, author string) bool {
	return author == "" || problemOf(lastSegment(problem.Path), problem.Data).owns(author)
}

func (d *Desk) maySendDiff(ctx context.Context, c Caller, problemID string) error {
	doc, err := d.Data.Get(ctx, "problems/"+problemID)
	if err != nil {
		return err
	}
	if !MaySendDiff(doc, c.Person) {
		return fmt.Errorf("%w: only the problem's owners, their agents and its house agents hand in a diff. Open a pull request, and hand that in", ErrNotAllowed)
	}
	return nil
}

// DiffIn names a hand-in.
type DiffIn struct {
	Handin string `json:"handin" jsonschema:"the hand-in's id, as in board:ID"`
}

// Diff is a change that was handed in as a diff, for whoever may read the hand-in.
func (d *Desk) Diff(ctx context.Context, as Client, handin string) (beta.Diff, error) {
	id := strings.TrimPrefix(handin, beta.OnBoard)
	if id == "" || strings.ContainsAny(id, "/?#") {
		return beta.Diff{}, fmt.Errorf("%q isn't a hand-in's id", handin)
	}
	h, err := as.Get(ctx, "handins/"+id)
	if err != nil {
		return beta.Diff{}, err
	}
	if !onBoard(str(h.Data, "patch")) {
		return beta.Diff{}, fmt.Errorf("hand-in %s is the pull request %s, and has no diff here", id, str(h.Data, "patch"))
	}
	return beta.Diff{Base: str(h.Data, "base"), Diff: str(h.Data, "diff")}, nil
}

// onBoard says that a change came as a diff, by its hand-in's link.
func onBoard(patch string) bool { return strings.HasPrefix(patch, beta.OnBoard) }

// changeText says in a brief where a change is.
func changeText(patch string) string {
	if !onBoard(patch) {
		return patch
	}
	id := strings.TrimPrefix(patch, beta.OnBoard)
	return fmt.Sprintf("the diff of hand-in %s (flyerbase desk diff -handin %s, or desk_diff, gives it and the commit that it is on)", id, id)
}

// whereIs says to whoever reads or judges a change where it is.
func whereIs(w *strings.Builder, pull string) {
	if !onBoard(pull) {
		field(w, "Pull request", pull)
		return
	}
	field(w, "The change", changeText(pull))
	w.WriteString("It has no pull request, and of its two commits git fetch brings only the older one. Check that one out in a copy of your own, save the diff to a file, and put it on top with git apply FILE.\n")
}
