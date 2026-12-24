package checker

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// What the branch's own history says about a pull request: that it merged,
// and that its work was taken back since (issue #344). A revert says what it
// reverts, in words that git and GitHub write, so this needs no access to
// the forge.

// Landing is the commit of the branch that took a pull request in.
type Landing struct {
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
}

// Landed finds the commit of the branch that took in pull request n, whose
// head was head when it was checked, between two of the branch's commits,
// from and to, and what became of it by to. It is nil if none did. A pull
// request rebased onto the branch leaves nothing to tell it by.
func (r *Repo) Landed(ctx context.Context, n int, head, from, to string) (*Landing, error) {
	ls, err := r.landings(ctx, from, to)
	if err != nil {
		return nil, err
	}
	for _, l := range slices.Backward(ls) {
		// A merge or a fast-forward brings head in, and so does a merge that
		// took in later commits of the pull request. A squash merge is one
		// commit whose subject ends with the pull request's number, as
		// GitHub writes it: "Fix the total (#12)".
		if !l.brought[head] && (l.root || !strings.HasSuffix(l.subject, "(#"+strconv.Itoa(n)+")")) {
			continue
		}
		out := &Landing{Commit: l.commit}
		if by := l.undoneBy; by != nil {
			out.Revert = &Revert{Commit: by.commit, At: by.at, Why: by.why()}
		}
		return out, nil
	}
	return nil, nil
}

// landing is one of the branch's own commits, with what it brought in and
// what it took back.
type landing struct {
	commit  string
	at      time.Time
	subject string
	root    bool // it has no parent
	// brought are the ids of the commits it brought in: itself, and what it
	// merged. changes are those of them that aren't merges.
	brought map[string]bool
	changes []string
	// messages are what all of those say, its own first.
	messages []string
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
	for _, x := range l.undid {
		x.undo(by)
	}
	for _, x := range l.redid {
		x.redo(by)
	}
}

// landings are the branch's own commits between from and to, oldest first,
// each with what became of it by to.
func (r *Repo) landings(ctx context.Context, from, to string) ([]*landing, error) {
	out, err := r.git(ctx, "log", "-z", "--format=%H%x1f%P%x1f%ct%x1f%B", from+".."+to)
	if err != nil {
		return nil, err
	}
	type commit struct {
		parents []string
		at      time.Time
		message string
	}
	commits := map[string]commit{}
	for e := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if e == "" {
			continue
		}
		f := strings.SplitN(e, "\x1f", 4)
		if len(f) != 4 {
			return nil, fmt.Errorf("git log: a commit in %d parts", len(f))
		}
		sec, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("git log: the time of %s: %w", f[0], err)
		}
		commits[f[0]] = commit{parents: strings.Fields(f[1]), at: time.Unix(sec, 0).UTC(), message: f[3]}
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
		ls = append(ls, &landing{commit: id, at: c.at, subject: strings.TrimSpace(subject), root: len(c.parents) == 0, brought: map[string]bool{}})
		if len(c.parents) == 0 {
			break
		}
		id = c.parents[0]
	}
	slices.Reverse(ls)

	seen := map[string]bool{}
	for i, l := range ls {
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
			}
			l.messages = append(l.messages, c.message)
			todo = append(todo, c.parents...)
		}
		l.settle(ls[:i], r.repository())
	}
	return ls, nil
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
// brought back.
func (l *landing) settle(earlier []*landing, repository string) {
	var commits, pulls []string
	for _, m := range l.messages {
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
	if m == nil || found {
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
// writes it in the subject of a squash merge and of a merge, or "".
func (l *landing) pull() string {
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
