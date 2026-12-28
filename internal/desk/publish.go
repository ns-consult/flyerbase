package desk

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
	"github.com/ns-consult/flyerbase/internal/query"
)

// Publishing (#347): a problem's tasks live in its repository, each a spec
// file with its locked tests, and the desk puts them on the problem. A new
// task is added; a changed spec becomes the task's newest version, which
// a lock assistant attacks, the checker writes a card for and a person or
// the problem's rules lock. Both are written with the caller's own
// credentials, so the rules decide who adds tasks and who drafts specs.

// maxSays is how many characters a version may say about itself.
const maxSays = 500

var (
	// ErrReplaced means the spec version was the task's before, and a newer
	// one has replaced it.
	ErrReplaced = errors.New("replaced already")
	// ErrNobodyLocks means no locker of the problem could lock the spec.
	ErrNobodyLocks = errors.New("nobody could lock it")
	// ErrRulesDont means that the problem's rules, which lock its specs, never
	// lock this one.
	ErrRulesDont = errors.New("the rules wouldn't lock it")
	// ErrClash means that the repository can't have the version's tests beside
	// those of another task.
	ErrClash = errors.New("its tests can't be there together with another task's")
)

// Published is a spec version on the desk.
type Published struct {
	Problem string `json:"problem"`
	Task    string `json:"task"`
	Title   string `json:"title"`
	// Spec is the version's document id, and SpecHash its spec file's hash.
	Spec     string `json:"spec"`
	SpecHash string `json:"specHash"`
	// NewTask says the task was added with this version, and New that the
	// version was. Neither is set when it was the task's newest already.
	NewTask bool `json:"newTask,omitempty"`
	New     bool `json:"new,omitempty"`
	// Released says that the caller had the task to write its tests, and that
	// this ended their lease.
	Released bool `json:"released,omitempty"`
}

// Publish puts one version of a task's spec on its problem, as c, whose
// credentials as carries: the spec file, and the locked tests it names,
// each under the source the spec gives it. The task is named as the spec
// is, and is added if it is new. Publishing a task's newest version again
// changes nothing, whoever published it, nor what that says about itself. A
// caller who had the task to write its tests is through with it, and Tokens is
// what those took, by their own count.
func (d *Desk) Publish(ctx context.Context, as Client, c Caller, in PublishIn) (Published, error) {
	if err := checkTokens(in.Tokens); err != nil {
		return Published{}, err
	}
	if in.Says = strings.TrimSpace(in.Says); utf8.RuneCountInString(in.Says) > maxSays || strings.ContainsFunc(in.Says, unicode.IsControl) || problems.Hides(in.Says) {
		return Published{}, fmt.Errorf("what a version says about itself (says) is one line of at most %d characters, with nothing in it that nobody would see", maxSays)
	}
	l, err := problems.CheckVersion(in.Spec, in.Files)
	if err != nil {
		return Published{}, err
	}
	if l.Spec.Problem != in.Problem {
		return Published{}, fmt.Errorf("the spec of task %s is for problem %q, not %s", l.Metadata.Name, l.Spec.Problem, in.Problem)
	}
	p, err := d.member(ctx, c, in.Problem)
	if err != nil {
		return Published{}, err
	}
	task := "tasks/" + l.Metadata.Name
	out, err := d.publish(ctx, as, c, p, l, in)
	if at, v := conflict(err); at == task {
		// The task was added a moment ago, by someone else or by a call
		// whose answer was lost, and the projection hadn't shown it yet.
		if _, err := d.Data.GetAt(ctx, task, v); err != nil {
			return Published{}, err
		}
		out, err = d.publish(ctx, as, c, p, l, in)
	}
	return out, err
}

// publish is Publish once the version holds together and c works on p.
func (d *Desk) publish(ctx context.Context, as Client, c Caller, p problem, l problems.Loaded, in PublishIn) (Published, error) {
	name, problemID := l.Metadata.Name, p.id
	out := Published{Problem: problemID, Task: name, Title: l.TaskTitle(), Spec: name + "-" + l.SHA256[:16], SpecHash: l.SHA256}
	t, err := d.Data.Get(ctx, "tasks/"+name)
	known := err == nil
	if err != nil && status(err) != 404 {
		return Published{}, err
	}
	if known {
		if str(t.Data, "problem") != problemID {
			return Published{}, fmt.Errorf("the name %s is taken by a task of another problem on this desk: name this one something else", name)
		}
		out.Title = str(t.Data, "title")
		newest, before, err := d.versions(ctx, name, l.SHA256)
		if err != nil {
			return Published{}, err
		}
		switch {
		case newest != "":
			out.Spec = newest
			return d.written(ctx, c, out, in.Tokens)
		case before != "":
			return Published{}, fmt.Errorf("%w: task %s had this very version before (%s), and a newer one took its place; change something in the spec, such as a comment, to publish it again", ErrReplaced, name, before)
		case str(t.Data, "status") != "open":
			return Published{}, fmt.Errorf("task %s is %s, so it takes no new spec: a changed task is a new task, with a name of its own", name, str(t.Data, "status"))
		}
		if err := d.notInParts(ctx, name); err != nil {
			return Published{}, err
		}
	}
	// A spec can't be deleted, so one that nobody could ever lock would
	// wait in the queue for good.
	if err := p.locksOnly(l); err != nil {
		return Published{}, err
	}
	if err := p.drafts(c); err != nil {
		return Published{}, err
	}
	b, err := d.board(ctx, p)
	if err != nil {
		return Published{}, err
	}
	if err := b.clashes(problems.TestFiles{Loaded: l, Files: in.Files}); err != nil {
		return Published{}, err
	}
	if !known {
		if err := d.addTask(ctx, as, c, out, l); err != nil {
			return Published{}, err
		}
		out.NewTask = true
	}
	// After the version and the end of the lease that it was written on, or
	// without them: the task is there by then.
	defer d.moved(problemID)
	if out, err = d.addVersion(ctx, as, c, out, in); err != nil {
		return out, err
	}
	return d.written(ctx, c, out, in.Tokens)
}

// locksOnly refuses a version that the problem's rules never lock, if they lock
// its specs.
func (p problem) locksOnly(l problems.Loaded) error {
	if extra := l.NotTests(); p.lockAfter > 0 && len(extra) > 0 {
		return fmt.Errorf("%w: problem %s's rules lock test files (*_test.go, or *.test.ts and its like) and what is in a testdata directory, and nothing else, and this version also brings %s; put what its tests need in a test file or under testdata/", ErrRulesDont, p.id, clip(strings.Join(extra, ", ")))
	}
	return nil
}

// drafts says why the problem has no use for tests from c, whatever is in them,
// if it has none.
func (p problem) drafts(c Caller) error {
	if p.holdMembers && c.Person != "" && !p.owns(c.Person) {
		return fmt.Errorf("%w: on problem %s, members make changes, attack tests and read what others did, but write no tests: other people's agents run those before its owner has looked at anything", ErrNotAllowed, p.id)
	}
	if p.lockAfter == 0 && len(p.lockers) > 0 && !slices.ContainsFunc(p.lockers, func(who string) bool { return who != c.Person }) {
		return fmt.Errorf("%w: you would be the spec's writer, and you are problem %s's only locker, and nobody locks a spec they wrote; publish it as one of the problem's house agents, or have its owner add a locker", ErrNobodyLocks, p.id)
	}
	if c.Agent != "" && c.Model == "" {
		return fmt.Errorf("%w: agent %s's token names no revision, so its spec couldn't say which model drafted it", ErrNotAllowed, c.Agent)
	}
	return nil
}

// clashes refuses a version whose tests can't be in the repository together with those
// of the problem's other tasks. Each version passes a check of its own, so nothing else
// would say so until the second one gets there, when its change is made already.
func (b *board) clashes(mine problems.TestFiles) error {
	var why []string
	ours := false // both change a file of the repository's own
	locks := newestLocks(b.locks)
	for _, id := range slices.Sorted(maps.Keys(b.tasks)) {
		status := str(b.tasks[id].Data, "status")
		if id == mine.Metadata.Name || status == "closed" || b.inParts(id) {
			continue // nobody makes the change that its tests would come with
		}
		for _, spec := range []dataapi.Doc{b.newest[id], b.specs[str(locks[id].Data, "spec")]} {
			l, err := problems.Parse(SpecFile, []byte(str(spec.Data, "body")))
			if err != nil {
				continue // the task has no such version
			}
			var found []string
			theirs := problems.TestFiles{Loaded: l, Files: filesOf(spec)}
			// A file that came with a task which is done is the repository's by now, and
			// a later task may change it.
			if same := mine.SameFiles(theirs); len(same) > 0 && status == "open" {
				found = append(found, fmt.Sprintf("those of %s bring %s too, with something else in it", id, clip(strings.Join(same, ", "))))
				ours = ours || slices.ContainsFunc(mine.Spec.Tests.Files, func(f problems.LockedFile) bool { return f.Replaces != "" && slices.Contains(same, f.Path) })
			}
			same := mine.SameNames(theirs)
			for _, dir := range slices.Sorted(maps.Keys(same)) {
				found = append(found, fmt.Sprintf("those of %s declare %s in %s too, and Go builds no package that has a name twice", id, clip(strings.Join(same[dir], ", ")), dir))
			}
			for _, f := range found {
				if !slices.Contains(why, f) {
					why = append(why, f)
				}
			}
		}
	}
	if len(why) == 0 {
		return nil
	}
	how := "Name each test file after its task, and begin the names of what it declares with the task's too"
	if ours {
		how += ". Only one task at a time can change a test file that the repository has: if yours has to, it needs that other task to be merged first"
	}
	return fmt.Errorf("%w: %s. %s", ErrClash, strings.Join(why, "; "), how)
}

// versions finds a task's spec version with the hash: newest is its id if
// it is the task's newest, before if a newer one has replaced it. One that was
// written against a change is a version of the task's only once it is locked.
func (d *Desk) versions(ctx context.Context, task, hash string) (newest, before string, err error) {
	where := []query.Filter{{Field: "task", Op: "==", Value: task}}
	docs, err := d.Data.Query(ctx, query.Query{Collection: "specs", Where: where})
	if err != nil {
		return "", "", err
	}
	if against := func(s dataapi.Doc) bool { return str(s.Data, "against") != "" }; slices.ContainsFunc(docs, against) {
		locks, err := d.Data.Query(ctx, query.Query{Collection: "locks", Where: where})
		if err != nil {
			return "", "", err
		}
		docs = slices.DeleteFunc(docs, func(s dataapi.Doc) bool {
			return against(s) && !slices.ContainsFunc(locks, func(l dataapi.Doc) bool { return str(l.Data, "spec") == lastSegment(s.Path) })
		})
	}
	if len(docs) == 0 {
		return "", "", nil
	}
	last := docs[0]
	for _, s := range docs {
		if newer(bornAt(s), s.Version, bornAt(last), last.Version) {
			last = s
		}
		if str(s.Data, "hash") == hash {
			before = lastSegment(s.Path)
		}
	}
	if str(last.Data, "hash") == hash {
		return lastSegment(last.Path), "", nil
	}
	return "", before, nil
}

// addTask adds the task a spec is for, as the caller. An agent that adds
// one names itself its lead, so it can't be the lock assistant that
// attacks the task's specs.
func (d *Desk) addTask(ctx context.Context, as Client, c Caller, p Published, l problems.Loaded) error {
	sum := sha256.Sum256([]byte(l.Spec.Brief.Objective))
	data := map[string]any{"problem": p.Problem, "title": p.Title, "contentHash": hex.EncodeToString(sum[:]), "status": "open", "createdAt": stamp(d.now())}
	if c.Agent != "" {
		data["lead"] = c.Agent
	}
	path := "tasks/" + p.Task
	res, err := as.Commit(ctx, dataapi.BatchWrite{Op: "create", Path: path, Data: data})
	if status(err) == 403 {
		return mayNotAdd(c, fmt.Sprintf("task %s to problem %s", p.Task, p.Problem))
	}
	if err != nil {
		return err
	}
	// The spec's rules look at its task, so the task has to show first.
	return d.shows(ctx, path, res)
}

// addVersion adds a version of the task's spec, as the caller.
func (d *Desk) addVersion(ctx context.Context, as Client, c Caller, p Published, in PublishIn) (Published, error) {
	data := map[string]any{"problem": p.Problem, "task": p.Task, "hash": p.SpecHash, "body": in.Spec, "createdAt": stamp(d.now())}
	if len(in.Files) > 0 {
		data["files"] = in.Files
	}
	if in.Says != "" {
		data["says"] = in.Says
	}
	if c.Person != "" {
		data["writer"] = c.Person
	}
	if c.Agent != "" {
		data["agent"], data["model"] = c.Agent, c.Model
	}
	path := "specs/" + p.Spec
	res, err := as.Commit(ctx, dataapi.BatchWrite{Op: "create", Path: path, Data: data})
	if at, v := conflict(err); at == path {
		// The same version, by someone else or by a call whose answer was lost.
		_, err := d.Data.GetAt(ctx, path, v)
		return p, err
	}
	if status(err) == 403 {
		return Published{}, fmt.Errorf("%w: %s can't draft a spec for task %s: its problem's owner and members do, and their agents and the problem's house agents with the desk or problems:spec scope", ErrNotAllowed, c, p.Task)
	}
	if err != nil {
		return Published{}, err
	}
	p.New = true
	// Wait for the projection to show it, so the lock queue does at once.
	return p, d.shows(ctx, path, res)
}

// shows waits for the projection to show what a commit wrote to path.
func (d *Desk) shows(ctx context.Context, path string, res dataapi.CommitResult) error {
	if len(res.Writes) == 0 {
		return nil
	}
	_, err := d.Data.GetAt(ctx, path, res.Writes[0].Version)
	return err
}
