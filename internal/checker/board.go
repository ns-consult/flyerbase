package checker

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/ns-consult/flyerbase/internal/beta"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/desk"
)

// errWork means that a hand-in doesn't name work that the checker can check, which its
// maker should know.
var errWork = errors.New("the hand-in")

// onBoard says that a hand-in's maker sent its change to the desk, as a diff, and not in a
// pull request.
func onBoard(h dataapi.Doc) bool { return strings.HasPrefix(str(h.Data, "patch"), beta.OnBoard) }

// workOf is what a hand-in brought, in repo's mirror if it came as a diff. Who may hand in
// like that is the desk's to say, but an agent can write a hand-in past it, so it is asked
// here as well.
func (w *Worker) workOf(ctx context.Context, repo *Repo, h dataapi.Doc) (work, error) {
	if !onBoard(h) {
		n, err := repo.PullRequest(str(h.Data, "patch"))
		if err != nil {
			return work{}, fmt.Errorf("%w %w", errWork, err)
		}
		return work{pull: n}, nil
	}
	if id := path.Base(h.Path); str(h.Data, "patch") != beta.OnBoard+id {
		return work{}, fmt.Errorf("%w names %q, and not itself", errWork, str(h.Data, "patch"))
	}
	p, err := w.Data.Get(ctx, "problems/"+str(h.Data, "problem"))
	if err != nil {
		return work{}, err
	}
	if !desk.MaySendDiff(p, str(h.Data, "author")) {
		return work{}, fmt.Errorf("%w came as a diff, which only the problem's owners and its house agents may send: open a pull request", errWork)
	}
	head, err := repo.made(ctx, beta.Diff{Base: str(h.Data, "base"), Diff: str(h.Data, "diff")})
	if errors.Is(err, beta.ErrDiff) {
		return work{}, fmt.Errorf("%w: %w", errWork, err)
	}
	return work{made: head}, err
}
