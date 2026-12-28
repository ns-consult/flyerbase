package job

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/beta"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// entry is a hand-in that passed, as it goes on the branch: in one commit, which
// says what it does and names its pull request.
type entry struct {
	task, handin string
	title, about string
	pull         int    // 0 for a change that came to the desk without one
	by           person // who opened the pull request
	at           time.Time
	beta.Work
	// from is what GitHub calls whoever opened the pull request, and now the newest
	// commit that it has.
	from, now string
}

func (e entry) change() beta.Change {
	return beta.Change{Task: e.task, Handin: e.handin, Head: e.Head}
}

// String names the entry in a sentence.
func (e entry) String() string { return "the change for " + e.task + e.number() }

// titled is the entry's title on one line, and its task where it has none.
func (e entry) titled() string { return firstOf(cut(e.title, problems.MaxTitle), e.task) }

// message is that of the entry's commit. The pull request in its first line and the
// hand-in in its last one are how the checker finds the change in a release.
func (e entry) message() string {
	about := wrap(cut(e.about, 500), 76)
	if len(beta.Taken(about)) > 0 { // it can't speak for other hand-ins
		about = ""
	}
	if about != "" {
		about += "\n\n"
	}
	return fmt.Sprintf("%s%s\n\n%s%s", e.titled(), e.number(), about, beta.ChangeLine(e.handin))
}

// number is the entry's pull request as it goes after a name, if it has one.
func (e entry) number() string {
	if e.pull == 0 {
		return ""
	}
	return fmt.Sprintf(" (#%d)", e.pull)
}

// person is who git says wrote a commit, or made it.
type person struct {
	name, email string
}

// bot is what GitHub calls the token of a repository's own workflows.
var bot = person{"github-actions[bot]", "41898282+github-actions[bot]@users.noreply.github.com"}

// repo is a clone of the repository. Nothing here checks anything out: agents
// wrote what it puts together, and none of that may run where the clone's
// credentials are.
type repo struct {
	run    problems.Git
	remote string
}

func (r repo) git(ctx context.Context, args ...string) (string, error) {
	out, err := r.run(ctx, nil, args...)
	return strings.TrimSpace(string(out)), err
}

// yes runs a git command that answers with its exit status: 0 is yes, 1 is no.
func (r repo) yes(ctx context.Context, args ...string) (bool, error) {
	_, err := r.run(ctx, nil, args...)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
}

// under says whether a commit has another in its history, or is that one.
func (r repo) under(ctx context.Context, older, newer string) (bool, error) {
	return r.yes(ctx, "merge-base", "--is-ancestor", older, newer)
}

// differ says whether two commits have different files.
func (r repo) differ(ctx context.Context, a, b string) (bool, error) {
	out, err := r.git(ctx, "diff-tree", "-r", "--name-only", "--no-renames", a, b)
	return out != "", err
}

// commit makes a commit of a tree. The same one again has the same id, so that
// what is known of it still holds.
func (r repo) commit(ctx context.Context, tree, message string, by person, at time.Time, parents ...string) (string, error) {
	args := []string{"commit-tree", "-m", message}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	date := at.UTC().Format(time.RFC3339)
	out, err := r.run(ctx, []string{"GIT_AUTHOR_NAME=" + by.name, "GIT_AUTHOR_EMAIL=" + by.email, "GIT_AUTHOR_DATE=" + date,
		"GIT_COMMITTER_NAME=" + bot.name, "GIT_COMMITTER_EMAIL=" + bot.email, "GIT_COMMITTER_DATE=" + date}, append(args, tree+"^{tree}")...)
	return strings.TrimSpace(string(out)), err
}

// line is a commit of the main branch and changes on top of it, each in one
// commit of its own. That is what a release brings.
type line struct {
	into    string
	on      []entry
	commits []string // those of on
	// needs are the tasks whose changes each of on doesn't merge without.
	needs [][]string
	// out are the changes that don't go with those before them.
	out []left
	// waits are the ones that may go with them later.
	waits []waiting
}

// left is a change that a line doesn't have.
type left struct {
	beta.Out
	// after is how many changes were on the line when this one didn't fit.
	after int
	entry entry
	// needs are the tasks that it only lacks a change for: it builds on one that the
	// branch doesn't have any more, and may go with the next one for the same task.
	needs []string
}

// waiting is a change that isn't on a line yet: until that is built on a newer commit of
// the main branch, or until there is another change for the tasks that it needs.
type waiting struct {
	entry
	needs []string
}

// head is the line's newest commit.
func (l line) head() string { return l.at(len(l.on)) }

// at is the newest commit of the line's first n changes.
func (l line) at(n int) string {
	if n == 0 {
		return l.into
	}
	return l.commits[n-1]
}

// first is the line as it was once it had n changes, with the ones that hadn't
// fitted by then.
func (l line) first(n int) line {
	out := line{into: l.into, on: l.on[:n:n], commits: l.commits[:n:n], needs: l.needs[:n:n]}
	for _, o := range l.out {
		if o.after <= n {
			out.out = append(out.out, o)
		}
	}
	return out
}

// builder makes lines.
type builder struct {
	repo
	// main and branch are what the reasons call the two branches.
	main, branch string
	// releases says that the job takes what is approved to the main branch, and held
	// why it can't yet take an approved change, by the hand-in.
	releases bool
	held     map[string]string
}

// line puts changes on a commit of the main branch, one after the other. One that
// doesn't go with those before it is left out, unless it goes with one after it.
func (b builder) line(ctx context.Context, into string, entries []entry) (line, error) {
	l := line{into: into}
	files := map[string][]string{} // that each on the line changes, by its hand-in
	add := func(e entry) error {
		if err := b.add(ctx, &l, e, files); err != nil {
			return fmt.Errorf("%s: %w", e, err)
		}
		return nil
	}
	for _, e := range entries {
		if err := add(e); err != nil {
			return line{}, err
		}
	}
	for {
		// When a change is made anew, those that build on it passed before it did.
		i := slices.IndexFunc(l.out, func(o left) bool { return len(o.needs) > 0 && o.after < len(l.on) })
		if i < 0 {
			return l, nil
		}
		e := l.out[i].entry
		l.out = slices.Delete(l.out, i, i+1)
		if err := add(e); err != nil {
			return line{}, err
		}
	}
}

// add puts a change on top of a line, or with those that it leaves out.
func (b builder) add(ctx context.Context, l *line, e entry, files map[string][]string) error {
	tree, conflicts, ok, err := e.Onto(ctx, b.run, l.head())
	if err != nil {
		return err
	}
	out := func(why string, needs ...string) {
		l.out = append(l.out, left{beta.Out{Change: e.change(), Why: why}, len(l.on), e, needs})
	}
	if !ok {
		why, needs, err := b.why(ctx, *l, e, conflicts, files)
		if err == nil {
			out(why, needs...)
		}
		return err
	}
	// No hand-in may change these, but the main branch may have moved a file of
	// this one's there since.
	if own, err := b.workflows(ctx, l.into, tree); err != nil {
		return err
	} else if len(own) > 0 {
		out(fmt.Sprintf("With it on %s, %s would change. What the repository's own workflows do is for a person to merge.", b.branch, some(own)))
		return nil
	}
	if files[e.handin], err = b.changes(ctx, e); err != nil {
		return err
	}
	needs, err := b.needs(ctx, *l, e, files)
	if err != nil {
		return err
	}
	c, err := b.commit(ctx, tree, e.message(), e.by, e.at, l.head())
	if err != nil {
		return err
	}
	l.on, l.commits, l.needs = append(l.on, e), append(l.commits, c), append(l.needs, needs)
	return nil
}

// workflows are the files that say what the repository's workflows do and that differ
// between a commit of the main branch and what is built on it. There may be none: the CI
// runs what they say with the repository's rights, and agents wrote the rest.
func (r repo) workflows(ctx context.Context, into, built string) ([]string, error) {
	out, err := r.run(ctx, nil, "diff-tree", "-r", "-z", "--name-only", "--no-renames", into, built, "--", ".github/")
	return split(out), err
}

// changes are the files that an entry changes, with both names of one that it
// renames.
func (b builder) changes(ctx context.Context, e entry) ([]string, error) {
	fork, err := problems.Fork(ctx, b.run, e.Base, e.Head)
	if err != nil {
		return nil, err
	}
	out, err := b.run(ctx, nil, "diff-tree", "-r", "-z", "--name-only", "--no-renames", fork, e.Head)
	return split(out), err
}

// needs are the tasks of the changes on a line that another doesn't merge
// without. Only those that change the same files can be: it starts with these and
// leaves out one after the other, for as long as it still merges.
func (b builder) needs(ctx context.Context, l line, e entry, files map[string][]string) ([]string, error) {
	var with []int
	for i, x := range l.on {
		if both(files[x.handin], files[e.handin]) {
			with = append(with, i)
		}
	}
	for _, i := range slices.Backward(slices.Clone(with)) {
		less := slices.DeleteFunc(slices.Clone(with), func(j int) bool { return j == i })
		if ok, err := b.goes(ctx, l, e, less); err != nil {
			return nil, err
		} else if ok {
			with = less
		}
	}
	var tasks []string
	for _, i := range with {
		tasks = append(tasks, l.on[i].task)
	}
	return tasks, nil
}

// goes says whether an entry merges on top of these of a line's changes, and what
// they need.
func (b builder) goes(ctx context.Context, l line, e entry, with []int) (bool, error) {
	has := map[string]bool{}
	for _, i := range with {
		has[l.on[i].task] = true
	}
	for i, x := range slices.Backward(l.on) {
		if has[x.task] {
			for _, t := range l.needs[i] {
				has[t] = true
			}
		}
	}
	at := l.into
	for _, x := range append(slices.Clone(l.on), e) {
		if x.handin != e.handin && !has[x.task] {
			continue
		}
		tree, _, ok, err := x.Onto(ctx, b.run, at)
		if err != nil || !ok {
			return false, err
		}
		if at, err = problems.CommitTree(ctx, b.run, tree, "with "+x.handin, at); err != nil {
			return false, err
		}
	}
	return true, nil
}

// why says what an entry that doesn't merge conflicts with, for whoever takes its
// task next: other changes on the line, or one that it builds on and that isn't
// there any more, or else the main branch. If nothing is wrong but that such a change
// is gone, needs are the tasks that the line has none for.
func (b builder) why(ctx context.Context, l line, e entry, conflicts []string, files map[string][]string) (why string, needs []string, err error) {
	under, err := b.buildsOn(ctx, l.into, e)
	if err != nil {
		return "", nil, err
	}
	var with, gone []string
	for _, x := range l.on {
		if both(files[x.handin], conflicts) && !slices.ContainsFunc(under, func(u below) bool { return u.handin == x.handin }) {
			with = append(with, x.String())
		}
	}
	var lost []below // without another change for the same task
	for _, u := range under {
		if u.landed || slices.ContainsFunc(l.on, func(x entry) bool { return x.handin == u.handin }) {
			continue
		}
		touches := both(u.files, conflicts)
		if touches {
			gone = append(gone, u.name)
		}
		if task := taskOf(u.handin); !slices.ContainsFunc(l.on, func(x entry) bool { return x.task == task }) {
			lost = append(lost, u)
			if touches && task != e.task { // or it would wait for itself
				needs = append(needs, task)
			}
		}
	}
	if len(needs) > 0 {
		if own, err := b.conflictsWith(ctx, l, e, lost); err != nil {
			return "", nil, err
		} else if own {
			gone, needs = nil, nil
		}
	}
	where := beta.Where(conflicts)
	switch {
	case len(needs) == 0 && len(with) > 0:
		return "It conflicts with " + list(with) + where + ".", nil, nil
	case len(gone) > 0:
		return fmt.Sprintf("It builds on %s, which %s doesn't have any more, and conflicts without %s%s.", list(gone), b.branch,
			plural(len(gone), "it", "them"), where), needs, nil
	default:
		return "It conflicts with " + b.main + where + ".", nil, nil
	}
}

// conflictsWith reports whether an entry conflicts with a line even if that gets back
// what the entry builds on. If that doesn't go there any more as it was, nobody can tell
// before there is another change for it, and it reports false.
func (b builder) conflictsWith(ctx context.Context, l line, e entry, lost []below) (bool, error) {
	at := l.head()
	for _, u := range slices.Backward(lost) {
		tree, _, ok, err := beta.Merge(ctx, b.run, "--merge-base="+u.commit+"^", at, u.commit)
		if err != nil || !ok {
			return false, err
		}
		if at, err = b.commit(ctx, tree, u.name, bot, e.at, at); err != nil {
			return false, err
		}
	}
	_, _, ok, err := e.Onto(ctx, b.run, at)
	return !ok && err == nil, err
}

// below is a change that was on the branch where an entry started from.
type below struct {
	commit       string
	handin, name string
	files        []string
	landed       bool // the main branch has it by now
}

// buildsOn are the changes that an entry was made on top of, as their commits on
// the branch say it, the last one first.
func (b builder) buildsOn(ctx context.Context, into string, e entry) ([]below, error) {
	fork, err := problems.Fork(ctx, b.run, e.Base, e.Head)
	if err != nil {
		return nil, err
	}
	commits, err := b.run(ctx, nil, "log", "-z", "--first-parent", "--format=%H%n%B", fork, "^"+into)
	if err != nil {
		return nil, err
	}
	var out []below
	for _, c := range split(commits) {
		id, message, _ := strings.Cut(c, "\n")
		handins := beta.Taken(message)
		if len(handins) != 1 {
			continue
		}
		subject, _, _ := strings.Cut(message, "\n")
		u := below{commit: id, handin: handins[0], name: "the change for " + taskOf(handins[0]) + number.FindString(subject)}
		names, err := b.run(ctx, nil, "diff-tree", "-r", "-z", "--name-only", "--no-renames", id+"^", id)
		if err != nil {
			return nil, err
		}
		u.files = split(names)
		tree, _, ok, err := beta.Merge(ctx, b.run, "--merge-base="+id+"^", into, id)
		if err != nil {
			return nil, err
		}
		if ok {
			has, err := b.git(ctx, "rev-parse", into+"^{tree}")
			if err != nil {
				return nil, err
			}
			u.landed = tree == has
		}
		out = append(out, u)
	}
	return out, nil
}

// number is the pull request at the end of a commit's first line.
var number = regexp.MustCompile(` \(#\d+\)$`)

// taskOf is the task of a hand-in, whose id ends in when it was made.
func taskOf(handin string) string {
	if i := strings.LastIndexByte(handin, '-'); i > 0 {
		return handin[:i]
	}
	return handin
}

// split takes apart what git ends with a zero byte each.
func split(out []byte) []string {
	return strings.FieldsFunc(string(out), func(r rune) bool { return r == 0 })
}

// both says whether two lists have something in common.
func both(a, b []string) bool {
	return slices.ContainsFunc(a, func(x string) bool { return slices.Contains(b, x) })
}
