package checker

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/beta"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// What the branch's own history says about a pull request: that it merged,
// in whichever way (issue #654), and that its work was taken back since (issue
// #344). A revert says what it reverts, in words that git and GitHub write, so
// this needs no access to the forge.

// Landing is what became of a pull request that the branch took in.
type Landing struct {
	// Commit is the branch's commit that has all of it.
	Commit string
	// Revert is the commit of the branch that took it back out, or nil
	// while it stands: nothing reverted it, or that was reverted too.
	Revert *Revert
}

// Revert is a commit of the branch that took earlier work back out.
type Revert struct {
	Commit string
	At     time.Time
	// Why is what its message says besides the words git and GitHub put in
	// every one, empty if that is nothing.
	Why string
	// Changes is how many changes of a release it took back out.
	Changes int
}

// Landed says what became of pull request n, whose head was head when it was
// checked, once the branch had taken it in between two of its commits, from
// and to. It is nil if the branch didn't.
func (r *Repo) Landed(ctx context.Context, n int, head, from, to string) (*Landing, error) {
	ls, err := r.landings(ctx, from, to)
	if err != nil || len(ls) == 0 {
		return nil, err
	}
	took := named(ls, n, head)
	if took == nil {
		// Then the work that passed its check is what counts. The pull request
		// may have another head by now, and whoever may push to it could make
		// that a copy of anything the branch took in.
		if ok, err := r.bring(ctx, head); err != nil || !ok {
			return nil, err
		}
		if took, err = r.unnamed(ctx, head, ls, from, to); err != nil || took == nil {
			return nil, err
		}
		for _, l := range took {
			l.number = strconv.Itoa(n)
		}
		r.settle(ls)
	}
	return became(took, ls), nil
}

// became says what became of a pull request that these of the landings took in.
func became(took, ls []*landing) *Landing {
	out := &Landing{Commit: took[len(took)-1].commit}
	if slices.ContainsFunc(took, func(l *landing) bool { return l.undoneBy == nil }) {
		return out // some of it stands
	}
	// The newest revert completed it. Any of them may say why.
	for _, by := range slices.Backward(ls) {
		if !slices.ContainsFunc(took, func(l *landing) bool { return l.undoneBy == by }) {
			continue
		}
		if out.Revert == nil {
			out.Revert = &Revert{Commit: by.commit, At: by.at}
			for _, l := range ls {
				if l.undoneBy == by {
					out.Revert.Changes += len(l.takes)
				}
			}
		}
		if out.Revert.Why = by.why(); out.Revert.Why != "" {
			break
		}
	}
	return out
}

// Released is Landed for a hand-in that a release may have brought to the
// branch, by itself or with others in one commit (issue #669). works are the
// hand-ins that passed on its problem, by their ids.
//
// The commit has a line that names the hand-in. That alone proves nothing:
// anyone whose pull request is merged can write one. It also has to have what all
// the hand-ins that it names change, one on top of the other.
func (r *Repo) Released(ctx context.Context, id string, works map[string]beta.Work, to string) (*Landing, error) {
	from, err := r.since(ctx, works[id])
	if err != nil {
		return nil, err
	}
	ls, err := r.landings(ctx, from, to)
	if err != nil {
		return nil, err
	}
	for _, l := range slices.Backward(ls) {
		if !slices.Contains(l.takes, id) || l.root {
			continue
		}
		if ok, err := r.brought(ctx, l, works); err != nil {
			return nil, err
		} else if ok {
			return became([]*landing{l}, ls), nil
		}
	}
	return nil, nil
}

// since is the commit after which the branch can have taken in some work: the one
// that it was checked against. If the repository has lost that, because it was on
// another branch, it is the work itself, which started before.
func (r *Repo) since(ctx context.Context, w beta.Work) (string, error) {
	for _, c := range []string{w.Base, w.Head} {
		if ok, err := r.bring(ctx, c); err != nil || ok {
			return c, err
		}
	}
	return "", fmt.Errorf("the repository has neither %s, which passed, nor %s, which it was checked against", w.Head, w.Base)
}

// brought says whether a landing has the changes of the hand-ins that it names,
// and the branch didn't before.
func (r *Repo) brought(ctx context.Context, l *landing, works map[string]beta.Work) (bool, error) {
	before, err := r.commit(ctx, l.commit+"^")
	if err != nil {
		return false, err
	}
	with := before
	for _, id := range l.takes {
		w, ok := works[id]
		if !ok {
			continue // if the rest doesn't fit without it, it doesn't count
		}
		for _, c := range []string{w.Base, w.Head} {
			if ok, err := r.bring(ctx, c); err != nil || !ok {
				return false, err
			}
		}
		tree, _, ok, err := w.Onto(ctx, r.with, with)
		if err != nil || !ok {
			return false, err
		}
		if with, err = problems.CommitTree(ctx, r.with, tree, "with "+id, with); err != nil {
			return false, err
		}
	}
	if had, err := r.has(ctx, before, with); err != nil || had {
		return false, err
	}
	return r.has(ctx, l.commit, with)
}

// Stands says what became of work that the branch took in with a commit: nil if
// the branch at to doesn't have the commit.
func (r *Repo) Stands(ctx context.Context, commit, to string) (*Landing, error) {
	if ok, err := r.bring(ctx, commit); err != nil || !ok {
		return nil, err
	}
	ls, err := r.landings(ctx, commit+"^", to)
	if err != nil {
		return nil, err
	}
	for i, l := range ls {
		if l.commit == commit {
			return became(ls[i:i+1], ls), nil
		}
	}
	return nil, nil
}

// named finds the landing that says it took in pull request n, whose head was
// head: the newest if several do.
func named(ls []*landing, n int, head string) []*landing {
	for i, l := range slices.Backward(ls) {
		// A merge or a fast-forward brings head in, and so does a merge that
		// took in later commits of the pull request. A squash merge is one
		// commit whose subject ends with the pull request's number, and a
		// merge's starts with it, as GitHub writes them: "Fix the total (#12)"
		// and "Merge pull request #12 from al/total".
		if l.brought[head] || !l.root && l.pull() == strconv.Itoa(n) {
			return ls[i : i+1]
		}
	}
	return nil
}

// unnamed finds the landings that took in all that a pull request changed up
// to head without saying so. A rebase puts new commits on the branch, one for
// each of the pull request's, with the authors and the messages they had, and a
// squash merge can have any subject. What tells is that the branch has all of
// it: merging head would change nothing, and would have before. Work that came
// in with a merge, or with a commit that says it is another pull request, was
// theirs, and a revert only brings back what was there before.
func (r *Repo) unnamed(ctx context.Context, head string, ls []*landing, from, to string) ([]*landing, error) {
	touched, err := r.touching(ctx, head, from, to)
	if err != nil || len(touched) == 0 {
		return nil, err
	}
	commits, err := r.log(ctx, to+".."+head)
	if err != nil {
		return nil, err
	}
	its := map[string]bool{}
	for _, c := range commits {
		its[c.written] = true
	}
	rebased := func(l *landing) bool {
		return slices.ContainsFunc(l.written, func(w string) bool { return its[w] })
	}
	for i, l := range slices.Backward(ls) {
		if !touched[l.commit] || l.root || !rebased(l) && (l.merge || l.pull() != "" || len(l.undid)+len(l.redid) > 0) {
			continue
		}
		if has, err := r.has(ctx, l.commit, head); err != nil {
			return nil, err
		} else if !has {
			continue
		}
		if had, err := r.has(ctx, l.commit+"^", head); err != nil {
			return nil, err
		} else if had {
			continue
		}
		// A rebase put the rest of it right before.
		first := i
		for first > 0 && rebased(ls[first-1]) {
			first--
		}
		return ls[first : i+1], nil
	}
	return nil, nil
}

// touching are the branch's own commits between from and to that change a
// file which the pull request whose head is head changes too.
func (r *Repo) touching(ctx context.Context, head, from, to string) (map[string]bool, error) {
	base, err := r.git(ctx, "merge-base", to, head)
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return nil, nil // they have no commit in common
		}
		return nil, err
	}
	out, err := r.git(ctx, "diff-tree", "-r", "-z", "--name-only", strings.TrimSpace(string(base)), head)
	if err != nil || len(out) == 0 {
		return nil, err
	}
	args := []string{"rev-list", "--first-parent", from + ".." + to, "--"}
	if files := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"); len(files) <= maxPaths {
		args = append(args, files...)
	}
	// The names are names, whatever a pattern would make of them.
	if out, err = r.gitWith(ctx, []string{"GIT_LITERAL_PATHSPECS=1"}, nil, args...); err != nil {
		return nil, err
	}
	commits := map[string]bool{}
	for _, id := range strings.Fields(string(out)) {
		commits[id] = true
	}
	return commits, nil
}

// maxPaths is how many paths one git command is given.
const maxPaths = 1000

// has says whether the branch at commit has all that head changes, so that
// merging it would change nothing.
func (r *Repo) has(ctx context.Context, commit, head string) (bool, error) {
	merged, _, ok, err := beta.Merge(ctx, r.with, "--allow-unrelated-histories", commit, head)
	if err != nil || !ok { // what git makes of a conflict can be the branch's own
		return false, err
	}
	tree, err := r.git(ctx, "rev-parse", "--verify", "--quiet", commit+"^{tree}")
	return err == nil && merged == strings.TrimSpace(string(tree)), err
}

// landing is one of the branch's own commits, with what it brought in and
// what it took back.
type landing struct {
	commit  string
	at      time.Time
	subject string
	root    bool // it has no parent
	merge   bool // it has several
	// number is that of the pull request it took in, when its subject
	// doesn't say so.
	number string
	// brought are the ids of the commits it brought in: itself, and what it
	// merged. changes are those of them that aren't merges, and written what
	// a rebase keeps of each.
	brought map[string]bool
	changes []string
	written []string
	// messages are what all of those say, its own first.
	messages []string
	// takes are the hand-ins that it names as those whose changes it has. Where
	// a merge brought a commit for each, those are its parts: landings of their
	// own, right before it. One can be reverted without the others.
	takes  []string
	parts  []*landing
	inside bool // it is a part
	// undid are the earlier landings that this one reverted, and redid the
	// ones it brought back.
	undid, redid []*landing
	// undoneBy is the landing that reverted this one, nil while it stands.
	undoneBy *landing
}

// undo takes a landing back out, as by does. What it had reverted is in
// again, then, and what it had brought back is out.
func (l *landing) undo(by *landing) {
	l.undoneBy = by
	for _, x := range l.parts {
		x.undo(by)
	}
	for _, x := range l.undid {
		x.redo(by)
	}
	for _, x := range l.redid {
		x.undo(by)
	}
}

// redo brings a landing back in, as by does, with all it did.
func (l *landing) redo(by *landing) {
	l.undoneBy = nil
	for _, x := range l.parts {
		x.redo(by)
	}
	for _, x := range l.undid {
		x.undo(by)
	}
	for _, x := range l.redid {
		x.redo(by)
	}
}

// logEntry is what git log says of a commit.
type logEntry struct {
	parents []string
	at      time.Time
	message string
	// written is what a rebase keeps of it: its author, when they wrote it,
	// and its message.
	written string
}

// log is the commits in a range, by their ids.
func (r *Repo) log(ctx context.Context, commits string) (map[string]logEntry, error) {
	out, err := r.git(ctx, "log", "-z", "--format=%H%x1f%P%x1f%ct%x1f%at %ae%x1f%B", commits)
	if err != nil {
		return nil, err
	}
	all := map[string]logEntry{}
	for e := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if e == "" {
			continue
		}
		f := strings.SplitN(e, "\x1f", 5)
		if len(f) != 5 {
			return nil, fmt.Errorf("git log: a commit in %d parts", len(f))
		}
		sec, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("git log: the time of %s: %w", f[0], err)
		}
		all[f[0]] = logEntry{parents: strings.Fields(f[1]), at: time.Unix(sec, 0).UTC(), message: f[4],
			written: f[3] + "\n" + strings.TrimSpace(f[4])}
	}
	return all, nil
}

// landings are the branch's own commits between from and to, oldest first,
// each with what became of it by to.
func (r *Repo) landings(ctx context.Context, from, to string) ([]*landing, error) {
	commits, err := r.log(ctx, from+".."+to)
	if err != nil {
		return nil, err
	}

	// The branch's own commits are each other's first parents. Another
	// repository's, merged into it, could have the same numbers.
	var ls []*landing
	for id := to; ; {
		c, ok := commits[id]
		if !ok {
			break
		}
		subject, _, _ := strings.Cut(c.message, "\n")
		ls = append(ls, &landing{commit: id, at: c.at, subject: strings.TrimSpace(subject), root: len(c.parents) == 0,
			merge: len(c.parents) > 1, brought: map[string]bool{}})
		if len(c.parents) == 0 {
			break
		}
		id = c.parents[0]
	}
	slices.Reverse(ls)

	seen := map[string]bool{}
	for _, l := range ls {
		todo := []string{l.commit}
		for len(todo) > 0 {
			id := todo[0]
			c, ok := commits[id]
			if todo = todo[1:]; !ok || seen[id] {
				continue
			}
			seen[id], l.brought[id] = true, true
			if len(c.parents) < 2 {
				l.changes = append(l.changes, id)
				l.written = append(l.written, c.written)
			}
			l.messages = append(l.messages, c.message)
			todo = append(todo, c.parents...)
		}
	}

	var all []*landing
	for _, l := range ls {
		if l.takes = beta.Taken(commits[l.commit].message); l.merge {
			// Its commits come newest first.
			for _, id := range slices.Backward(l.changes) {
				c := commits[id]
				if takes := beta.Taken(c.message); len(takes) > 0 {
					subject, _, _ := strings.Cut(c.message, "\n")
					l.parts = append(l.parts, &landing{commit: id, at: c.at, subject: strings.TrimSpace(subject), inside: true,
						root: len(c.parents) == 0, brought: map[string]bool{id: true}, changes: []string{id}, written: []string{c.written},
						messages: []string{c.message}, takes: takes})
				}
			}
			if len(l.parts) > 0 {
				l.takes = nil
			}
		}
		all = append(append(all, l.parts...), l)
	}
	r.settle(all)
	return all, nil
}

// settle works out what became of each landing.
func (r *Repo) settle(ls []*landing) {
	for _, l := range ls {
		l.undid, l.redid, l.undoneBy = nil, nil, nil
	}
	for i, l := range ls {
		l.settle(ls[:i], r.repository())
	}
}

var (
	// revertsCommit is git's own line in a revert, with a short id when it
	// was asked for a reference.
	revertsCommit = regexp.MustCompile(`\bThis reverts commit ([0-9a-f]{7,64})\b`)
	// revertsPull is the line GitHub writes in the description of a pull
	// request that reverts another, which may end up in its commit.
	revertsPull = regexp.MustCompile(`(?m)^Reverts (?:([\w.-]+/[\w.-]+))?#(\d+)\s*$`)
	// quoted is a line of another message, such as the one brought back.
	quoted = regexp.MustCompile(`(?m)^\s*>.*$`)
	// revertSubject is the subject of either, with the one it is about, and
	// the number of its own pull request.
	revertSubject = regexp.MustCompile(`^(Revert|Reapply) "(.*)"(?: \(#\d+\))?$`)
	pullSubject   = regexp.MustCompile(` \(#(\d+)\)$`)
	mergeSubject  = regexp.MustCompile(`^Merge pull request #(\d+) from `)
)

// settle works out which of the earlier landings this one took back or
// brought back. What a hand-in's change is called and says comes from agents, and
// has no say in what became of others.
func (l *landing) settle(earlier []*landing, repository string) {
	var commits, pulls []string
	for _, m := range l.messages {
		if len(beta.Taken(m)) > 0 {
			continue
		}
		m = quoted.ReplaceAllString(m, "")
		for _, f := range revertsCommit.FindAllStringSubmatch(m, -1) {
			commits = append(commits, f[1])
		}
		for _, f := range revertsPull.FindAllStringSubmatch(m, -1) {
			if f[1] == "" || strings.EqualFold(f[1], repository) {
				pulls = append(pulls, f[2])
			}
		}
	}
	named := func(id string) bool {
		return slices.ContainsFunc(commits, func(c string) bool { return strings.HasPrefix(id, c) })
	}
	// The newest first, as git takes them back: a revert before what it had
	// reverted.
	found := false
	for _, x := range slices.Backward(earlier) {
		// Some of a merge's commits aren't the whole of it.
		whole := len(x.changes) > 0 && !slices.ContainsFunc(x.changes, func(id string) bool { return !named(id) })
		if !named(x.commit) && !whole && !slices.Contains(pulls, x.pull()) {
			continue
		}
		found = true
		if x.undoneBy == nil {
			l.undid = append(l.undid, x)
			x.undo(l)
		}
	}
	// A squash merge can leave the subject alone to tell by, and the id in a
	// message can be the one its commit had before a squash merge. It is
	// about the newest one of that subject, then.
	m := revertSubject.FindStringSubmatch(l.subject)
	if m == nil || found || len(l.takes) > 0 {
		return
	}
	for _, x := range slices.Backward(earlier) {
		if x.subject != m[2] && pullSubject.ReplaceAllString(x.subject, "") != m[2] {
			continue
		}
		switch {
		case m[1] == "Revert" && x.undoneBy == nil:
			l.undid = append(l.undid, x)
			x.undo(l)
			return
		case m[1] == "Reapply" && x.undoneBy != nil:
			l.redid = append(l.redid, x)
			x.redo(l)
			return
		}
	}
}

// pull is the number of the pull request that a landing took in, as GitHub
// writes it in the subject of a squash merge and of a merge, or "". What a
// merge brought in says nothing of the branch's pull requests.
func (l *landing) pull() string {
	if l.number != "" || l.inside {
		return l.number
	}
	for _, re := range []*regexp.Regexp{pullSubject, mergeSubject} {
		if m := re.FindStringSubmatch(l.subject); m != nil {
			return m[1]
		}
	}
	return ""
}

// repository is the owner and the name in the repository's web address.
func (r *Repo) repository() string {
	parts := strings.Split(strings.TrimSuffix(r.URL, "/"), "/")
	return strings.Join(parts[max(0, len(parts)-2):], "/")
}

var (
	// revertWords is git's sentence in a revert, whole.
	revertWords = regexp.MustCompile(`This reverts commit [0-9a-f]{7,64}(?: \(.*, \d{4}-\d\d-\d\d\))?(?:,\s+reversing\s+changes made to [0-9a-f]{7,64})?\.?`)
	// noReason is a line that says nothing about why: a standard subject,
	// GitHub's line, a rule, or a trailer.
	noReason   = regexp.MustCompile(`^(?:\* )?(?:Revert|Reapply) ".*"(?: \(#\d+\))?$|^Merge pull request #\d+ from |^Reverts (?:[\w.-]+/[\w.-]+)?#\d+$|^-{3,}$|^(?:[A-Za-z-]+-[Bb]y|Change-Id|Claude-Session): `)
	blankLines = regexp.MustCompile(`\n{3,}`)
)

// maxReason is how long a rejection's reason may be, in characters.
const maxReason = 1000

// why is the reason a landing that reverted others gives: in its own
// message, or else in that of a revert it merged.
func (l *landing) why() string {
	for i, m := range l.messages {
		if i == 0 || revertsCommit.MatchString(m) {
			if why := whyReverted(m); why != "" {
				return why
			}
		}
	}
	return ""
}

// whyReverted is what a revert's message says besides the words that git
// and GitHub put in every one, and the trailers.
func whyReverted(message string) string {
	subject, message, _ := strings.Cut(message, "\n")
	lines := []string{pullSubject.ReplaceAllString(strings.TrimSpace(subject), ""), ""}
	for line := range strings.SplitSeq(revertWords.ReplaceAllString(message, ""), "\n") {
		lines = append(lines, strings.TrimRight(line, " \t\r"))
	}
	lines = slices.DeleteFunc(lines, noReason.MatchString)
	return reason(blankLines.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}

// reason is why, cut to what a rejection's reason may have.
func reason(why string) string {
	r := []rune(strings.TrimSpace(why))
	if len(r) > maxReason {
		return strings.TrimSpace(string(r[:maxReason-1])) + "…"
	}
	return string(r)
}
