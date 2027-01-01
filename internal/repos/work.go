package repos

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Step is a run of changes, one right after the other: from the commit On to Commit.
type Step struct {
	On, Commit string
}

// maxSteps is how many changes for one item count as its work.
const maxSteps = 50

// At are the files of any version that the project has had.
func (s *Store) At(ctx context.Context, project, commit string) (map[string][]byte, error) {
	if !commitName.MatchString(commit) {
		return nil, fmt.Errorf("%w: a commit has 40 hex digits", ErrBad)
	}
	dir, unlock, err := s.lock(project)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return read(ctx, dir, commit)
}

// Work is what was done for an item that isn't released yet, the oldest first, with the
// diff of it. A tool puts an item online in several changes, and others' come in between:
// those aren't in it.
func (s *Store) Work(ctx context.Context, project, task string) ([]Step, string, error) {
	dir, unlock, err := s.lock(project)
	if err != nil {
		return nil, "", err
	}
	defer unlock()
	now, err := released(ctx, dir)
	if err != nil || now.Beta == "" || task == "" {
		return nil, "", err
	}
	log, err := git(ctx, dir, nil, "log", "-z", "--first-parent", "--max-count="+strconv.Itoa(maxWaiting), "--format=%H%x1f%P%x1f%(trailers:key="+taskKey+",valueonly,separator=)", now.Beta, "^"+now.Releases[0].Source)
	if err != nil {
		return nil, "", err
	}
	var steps []Step // the newest first
	n := 0
	for l := range strings.SplitSeq(string(log), "\x00") {
		f := strings.Split(strings.TrimSpace(l), "\x1f")
		if len(f) != 3 || strings.TrimSpace(f[2]) != task || f[1] == "" || n == maxSteps {
			continue
		}
		n++
		if i := len(steps) - 1; i >= 0 && steps[i].On == f[0] {
			steps[i].On = f[1]
		} else {
			steps = append(steps, Step{On: f[1], Commit: f[0]})
		}
	}
	slices.Reverse(steps)
	var diff strings.Builder
	for _, st := range steps {
		out, err := git(ctx, dir, nil, "diff-tree", "-p", "--no-ext-diff", "--no-textconv", "--full-index", st.On, st.Commit)
		if err != nil {
			return nil, "", err
		}
		diff.Write(out)
	}
	return steps, diff.String(), nil
}
