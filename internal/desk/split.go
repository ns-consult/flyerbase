package desk

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
	"github.com/ns-consult/flyerbase/internal/query"
)

// An item that is too big for one change (#674). Whoever is to write its tests finds
// that out, and names the parts that they would make it in. The desk asks on the
// problem's board whether to, and nobody works on the item until somebody has answered.
// With a yes, each part is a task like any other, with tests and a change of its own, that
// waits for the parts which have to be there first. The item stays on the board in the
// words of whoever asked for it, and is done once its parts are.

// maxPartsOf is how many tasks an item is made in at most, the parts of its parts
// included: past that, it is a plan of its own that a person should make.
const maxPartsOf = 12

var (
	// ErrInParts means that a task is made in parts, so that the work is on those.
	ErrInParts = errors.New("it is made in parts")
	// ErrAnswered means that a question got its answer already.
	ErrAnswered = errors.New("answered already")
)

// tree is a problem's tasks, with how its items are made in parts.
type tree struct {
	tasks map[string]dataapi.Doc
	// parts are the tasks that an item is made in, in the order in which they were
	// named, without those that were closed since. A part can have parts of its own.
	parts map[string][]string
}

func treeOf(tasks []dataapi.Doc) tree {
	t := tree{tasks: map[string]dataapi.Doc{}, parts: map[string][]string{}}
	for _, doc := range tasks {
		id := lastSegment(doc.Path)
		t.tasks[id] = doc
		if of := str(doc.Data, "partOf"); of != "" && str(doc.Data, "status") != "closed" {
			t.parts[of] = append(t.parts[of], id)
		}
	}
	for _, parts := range t.parts {
		slices.SortFunc(parts, t.first)
	}
	return t
}

// inParts says that an open task is made in parts, which may be done by now.
func (t tree) inParts(id string) bool {
	return len(t.parts[id]) > 0 && str(t.tasks[id].Data, "status") == "open"
}

// aName is a word that could be a task's name.
var aName = regexp.MustCompile(`[a-z0-9]+(?:-[a-z0-9]+)*`)

// named is the other task that a note about this one names first, or none. It passes
// over an item that this is a part of and a task that comes after this one, since
// neither can be done before it, and over a name that is a plain word too.
func (t tree) named(note, id string) string {
	for _, word := range aName.FindAllString(note, -1) {
		if _, ok := t.tasks[word]; ok && strings.ContainsAny(word, "-0123456789") && !t.within(id, word) && !t.comesAfter(word, id) {
			return word
		}
	}
	return ""
}

// over says that nobody has anything left to do for a task: it is done or closed, or
// made in parts of which that is true.
func (t tree) over(id string) bool {
	if t.inParts(id) {
		return !slices.ContainsFunc(t.parts[id], func(part string) bool { return !t.over(part) })
	}
	return str(t.tasks[id].Data, "status") != "open"
}

// waitsFor are the parts that have to be there before anybody works on a task: those
// that it comes after, and those that the items which it is a part of come after.
func (t tree) waitsFor(id string) []string {
	var out []string
	for ; id != ""; id = str(t.tasks[id].Data, "partOf") {
		for _, before := range strs(t.tasks[id].Data, "after") {
			if !t.over(before) {
				out = append(out, before)
			}
		}
	}
	return out
}

// wanted says that somebody can work on a task now: it is open, isn't made in parts, and
// waits for no other part.
func (t tree) wanted(id string) bool {
	return str(t.tasks[id].Data, "status") == "open" && !t.inParts(id) && len(t.waitsFor(id)) == 0
}

// comesAfter says that a task waits for another one, or for an item that this is a part
// of, by itself or through what it waits for.
func (t tree) comesAfter(id, other string) bool {
	return slices.ContainsFunc(t.waitsFor(id), func(before string) bool { return t.within(other, before) || t.comesAfter(before, other) })
}

// within says that a task is the item, or one of its parts, or one of theirs.
func (t tree) within(id, item string) bool {
	for ; id != ""; id = str(t.tasks[id].Data, "partOf") {
		if id == item {
			return true
		}
	}
	return false
}

// under are the tasks that belong to an item, its parts and theirs, in the order in which
// they were made: those that wants, by their status.
func (t tree) under(item string, wants func(status string) bool) []string {
	var out []string
	for id, doc := range t.tasks {
		if id != item && t.within(id, item) && wants(str(doc.Data, "status")) {
			out = append(out, id)
		}
	}
	slices.SortFunc(out, t.first)
	return out
}

// first puts tasks in the order in which they were made.
func (t tree) first(x, y string) int {
	return cmp.Or(taskCreated(t.tasks[x]).Compare(taskCreated(t.tasks[y])), strings.Compare(x, y))
}

// notInParts refuses an open task that is made in parts, to somebody who wants to do
// something with the task itself.
func (d *Desk) notInParts(ctx context.Context, task string) error {
	docs, err := d.Data.Query(ctx, query.Query{Collection: "tasks", Where: []query.Filter{{Field: "partOf", Op: query.OpEq, Value: task}}})
	if err != nil {
		return err
	}
	if parts := treeOf(docs).parts[task]; len(parts) > 0 {
		return fmt.Errorf("task %s: %w, and those are tasks of their own: %s", task, ErrInParts, listed(parts))
	}
	return nil
}

// Whole is an item that a task is a part of, for whoever works on the task or decides
// about it.
type Whole struct {
	Task  string `json:"task"`
	Title string `json:"title"`
	// Wants is what all of its parts are for together, in the words of whoever asked
	// for it.
	Wants string `json:"wants"`
	// Parts are the tasks that it is made in, in their order.
	Parts []PartOf `json:"parts"`

	said []Message
}

// PartOf is one of the tasks that an item is made in.
type PartOf struct {
	Task  string `json:"task"`
	Title string `json:"title"`
	// After are the parts that it comes after, Done says that it is done, and This that
	// it is the one that was asked about.
	After []string `json:"after,omitempty"`
	Done  bool     `json:"done,omitempty"`
	This  bool     `json:"this,omitempty"`
}

// whole are the items that a task is a part of, the one that somebody asked for first.
func (t tree) whole(id string) []Whole {
	var out []Whole
	for of := str(t.tasks[id].Data, "partOf"); of != ""; id, of = of, str(t.tasks[of].Data, "partOf") {
		m := t.tasks[of].Data
		w := Whole{Task: of, Title: str(m, "title"), Wants: str(m, "wants")}
		for _, part := range t.parts[of] {
			p := t.tasks[part].Data
			w.Parts = append(w.Parts, PartOf{Task: part, Title: str(p, "title"), After: strs(p, "after"), Done: t.over(part), This: part == id})
		}
		out = append(out, w)
	}
	slices.Reverse(out)
	return out
}

// wholeOf is whole for a task, with what was said about those items on the board.
func (d *Desk) wholeOf(ctx context.Context, p problem, task dataapi.Doc) ([]Whole, error) {
	if str(task.Data, "partOf") == "" {
		return nil, nil
	}
	tasks, err := d.byProblem(ctx, "tasks", p.id)
	if err != nil {
		return nil, err
	}
	out := treeOf(tasks).whole(lastSegment(task.Path))
	for i := range out {
		said, err := d.saidOf(ctx, p, out[i].Task)
		if err != nil {
			return nil, err
		}
		// Its parts say already that somebody agreed to them.
		out[i].said = slices.DeleteFunc(said, func(m Message) bool { return strings.HasPrefix(m.Asked, tooBig) && saysYes(m.Text) })
	}
	return out, nil
}

// wholeText says in a brief what a task is a part of.
func wholeText(ws []Whole) string {
	if len(ws) == 0 {
		return ""
	}
	var w strings.Builder
	what, this := "Part of", "this task is in it"
	for i, of := range ws {
		if i == len(ws)-1 {
			this = "this task"
		}
		field(&w, what, fmt.Sprintf("%s (%s), which is too big for one change, so it is made in parts", of.Title, of.Task))
		field(&w, "What they are for together", indent(of.Wants))
		names := map[string]string{}
		for _, p := range of.Parts {
			names[p.Task] = p.Title
		}
		w.WriteString("Its parts:\n")
		for _, p := range of.Parts {
			var is []string
			switch {
			case p.This:
				is = append(is, this)
			case p.Done:
				is = append(is, "done")
			}
			if len(p.After) > 0 && !p.Done {
				var after []string
				for _, a := range p.After {
					after = append(after, cmp.Or(names[a], a))
				}
				is = append(is, "after "+listed(after))
			}
			fmt.Fprintf(&w, "- %s (%s)", p.Title, p.Task)
			if len(is) > 0 {
				w.WriteString(": " + strings.Join(is, ", "))
			}
			w.WriteString("\n")
		}
		w.WriteString(saidText(of.said))
		what = "Within that, part of"
	}
	w.WriteString("Only its own part is asked for here: somebody else makes the others.\n")
	return w.String()
}

// listed names some things in a sentence: a, b and c.
func listed(names []string) string {
	if n := len(names); n > 1 {
		return strings.Join(names[:n-1], ", ") + " and " + names[n-1]
	}
	return strings.Join(names, "")
}

// Split is how whoever was to write the tests of an item would make it in parts.
type Split struct {
	// ID names it: it is how their lease on the item ended.
	ID     string `json:"id"`
	Holder string `json:"holder"`
	Agent  string `json:"agent,omitempty"`
	Model  string `json:"model,omitempty"`
	Seat   string `json:"seat"`
	// Parts are the tasks that they would make of it, in their order.
	Parts []problems.Part `json:"parts"`
	// Question is the note on the board that asks for a yes, and At when it did.
	Question string    `json:"question"`
	At       time.Time `json:"at"`
	// MayAgree says that whoever asked for this may say that yes. It is false once
	// somebody has.
	MayAgree bool `json:"mayAgree,omitempty"`
	// Agreed is who said yes, once somebody has: then the parts are tasks. Refused is
	// the agent that said no, until somebody names others or writes the item's tests.
	Agreed  *Decision `json:"agreed,omitempty"`
	Refused *Decision `json:"refused,omitempty"`

	byAgents bool // that one may still say yes, or no
}

// Decision is who said whether to make an item in parts, and when: a person with their
// yes to the question on the board, or an agent (JudgeSplit), which says why.
type Decision struct {
	Holder string    `json:"holder"`
	Agent  string    `json:"agent,omitempty"`
	Model  string    `json:"model,omitempty"`
	Seat   string    `json:"seat"`
	Says   string    `json:"says,omitempty"`
	At     time.Time `json:"at"`
	// Tokens is what that took an agent, by its own count.
	Tokens int64 `json:"tokens,omitempty"`

	agrees bool
	task   string   // the item
	parts  []string // the tasks that a yes made
}

func decisionOf(doc dataapi.Doc) *Decision {
	m := doc.Data
	c := Caller{Person: str(m, "person"), Agent: str(m, "agent"), Model: str(m, "model")}
	agrees, _ := m["agrees"].(bool)
	return &Decision{Holder: c.holder(), Agent: c.Agent, Model: c.Model, Seat: seatOf(c.holder(), c.Agent), Says: str(m, "says"), At: timeOf(m, "createdAt"),
		Tokens: tokensOf(m, "tokens"), agrees: agrees, task: str(m, "task"), parts: strs(m, "parts")}
}

// decisions are what was said to parts on a problem, by the release that names those.
func (d *Desk) decisions(ctx context.Context, problemID string) (map[string]*Decision, error) {
	docs, err := d.byProblem(ctx, "splits", problemID)
	if err != nil {
		return nil, err
	}
	out := map[string]*Decision{}
	for _, doc := range docs {
		out[lastSegment(doc.Path)] = decisionOf(doc)
	}
	return out, nil
}

// beforeAYes says that the tasks of b were read before somebody's yes, and the notes after
// it. The parts that it made are missing then, and their item looks as if somebody had
// answered in other words, so that it went out to have its tests written.
func (b *board) beforeAYes() bool {
	for _, a := range b.decided {
		for _, part := range a.parts {
			if _, ok := b.tasks[part]; !ok {
				return true
			}
		}
	}
	return false
}

// madeBy is who made a task with their yes, if it is a part of an item.
func (b *board) madeBy(task string) *Decision {
	for _, a := range b.decided {
		if slices.Contains(a.parts, task) {
			return a
		}
	}
	return nil
}

// splitOf is how an item is made in parts, how it would be with the yes that it waits for,
// or how an agent said that it shouldn't be, by the leases of those who were to write its
// tests.
func (b *board) splitOf(p problem, ts TaskStatus, writes []Release) *Split {
	split := func(r Release) *Split {
		return &Split{ID: r.id, Holder: r.Holder, Agent: r.Agent, Model: r.Model, Seat: seatOf(r.Holder, r.Agent), Parts: r.Parts, Question: r.Question, At: r.At}
	}
	var last *Release // that named parts
	for _, r := range slices.Backward(writes) {
		is := b.decided[r.id]
		if out := split(r); len(ts.Parts) > 0 && is != nil && is.agrees {
			out.Agreed = is
			return out
		} else if ts.waitsForYes(r.Question) {
			out.byAgents = b.byAgents(p, writes)
			return out
		}
		if last == nil && len(r.Parts) > 0 {
			last = &r
		}
	}
	if last == nil || ts.Status != "open" {
		return nil
	}
	newest, drafted := b.newest[ts.Task]
	if is := b.decided[last.id]; is != nil && !is.agrees && (!drafted || last.logged.After(bornAt(newest))) {
		out := split(*last)
		out.Refused = is
		return out
	}
	return nil
}

// waitsForYes says that an item waits for an answer to this question, which is whether to
// make it in parts.
func (ts TaskStatus) waitsForYes(question string) bool {
	return slices.ContainsFunc(ts.Attention, func(a Attention) bool { return a.Reason == NeedsSplit && a.Note != "" && a.Note == question })
}

// partsOf reads the parts that a release names.
func partsOf(release map[string]any) []problems.Part {
	list, _ := release["parts"].([]any)
	var out []problems.Part
	for _, v := range list {
		m, _ := v.(map[string]any)
		p := problems.Part{Title: str(m, "title"), Wants: str(m, "wants")}
		after, _ := m["after"].([]any)
		for _, n := range after {
			if f, ok := n.(float64); ok {
				p.After = append(p.After, int(f))
			}
		}
		out = append(out, p)
	}
	return out
}

// gather says of the items on a problem's board that are made in parts when they were
// done and released, by their parts.
func gather(tasks []TaskStatus) {
	at := map[string]*TaskStatus{}
	for i := range tasks {
		at[tasks[i].Task] = &tasks[i]
	}
	var of func(ts *TaskStatus)
	of = func(ts *TaskStatus) {
		if ts.State != StateMerged || len(ts.Parts) == 0 {
			return
		}
		out := true // that a release took all of them
		var last *Released
		for _, id := range ts.Parts {
			part := at[id]
			of(part)
			ts.DoneAt, ts.at = latest(ts.DoneAt, part.DoneAt), latest(ts.at, part.at)
			switch r := part.Released; {
			case r == nil:
				out = false
			case last == nil || r.At.After(last.At):
				last = r
			}
		}
		if out {
			ts.Released = last
		}
	}
	for i := range tasks {
		of(&tasks[i])
	}
}

// ReleaseInParts gives an item back that the caller has to write tests for, since it is
// too big for one change, and names the parts that they would make it in. The desk asks
// on the problem's board whether to, with note, and the item waits for the answer.
// ReleaseInParts returns the question's id.
func (d *Desk) ReleaseInParts(ctx context.Context, c Caller, task, note string, parts []problems.Part, tokens int64) (question string, err error) {
	if parts, err = problems.CheckParts(parts); err != nil {
		return "", err
	}
	for i, p := range parts {
		if what := secretIn(p.Title + "\n" + p.Wants); what != "" {
			return "", fmt.Errorf("%w: part %d looks as if it had %s in it, which everyone who reads the problem would see: leave it out", problems.ErrParts, i+1, what)
		}
	}
	if strings.TrimSpace(note) != "" {
		if note, err = CheckNote(note); err != nil {
			return "", err
		}
	}
	if err := checkTokens(tokens); err != nil {
		return "", err
	}
	err = d.onHeld(ctx, c, task, func(l Lease) (err error) {
		if question, err = d.endInParts(ctx, c, l, strings.TrimSpace(note), parts, tokens); err != nil {
			return err
		}
		d.Visited(ctx, c, l.Problem, Visit{Did: DidGiveBack, Task: l.Task})
		return nil
	})
	return question, err
}

// endInParts ends the lease of whoever would make an item in parts, and asks on the board
// whether to, in one batch.
func (d *Desk) endInParts(ctx context.Context, c Caller, l Lease, note string, parts []problems.Part, tokens int64) (string, error) {
	if l.For != ForTests {
		return "", fmt.Errorf("%w: whoever writes a task's tests says in which parts to make it, and you have task %s to make its change. Give it back as too_big without them, and say in the note what is too much", problems.ErrParts, l.Task)
	}
	docs, err := d.byProblem(ctx, "tasks", l.Problem)
	if err != nil {
		return "", err
	}
	t := treeOf(docs)
	if str(t.tasks[l.Task].Data, "wants") == "" {
		return "", fmt.Errorf("%w: only an item that somebody asked for in words is made in parts, and task %s was published with its tests. Publish a version of those that asks for less, or give it back without parts", problems.ErrParts, l.Task)
	}
	top := l.Task
	if of := t.whole(l.Task); len(of) > 0 {
		top = of[0].Task
	}
	if n := len(t.under(top, func(status string) bool { return status != "closed" })); n+len(parts) > maxPartsOf {
		return "", fmt.Errorf("%w: item %s has %d already, and with these it would be made in more than %d tasks. Name fewer, or give it back without parts, and say in the note what a person should take out of it", problems.ErrParts, top, n, maxPartsOf)
	}
	q := Note{Holder: c.holder(), Agent: c.Agent, Model: c.Model, Task: l.Task, Text: splitText(parts, note), Question: true, At: d.now()}
	for range tries {
		write := q.write(l.Problem)
		writes := l.ending(map[string]string{"reason": ReasonGaveUp, "why": WhyTooBig, "note": clip(note), "question": q.ID}, tokens, q.At)
		for _, w := range writes {
			if w.Op == "create" {
				w.Data["parts"] = parts
			}
		}
		_, err := d.Data.Commit(ctx, append(writes, write)...)
		if path, _ := conflict(err); path == write.Path { // another note got that moment
			q.At = q.At.Add(time.Nanosecond)
			continue
		}
		if err != nil {
			return "", err
		}
		d.moved(l.Problem)
		return q.ID, nil
	}
	return "", errors.New("others wrote at the same moment: give it back again")
}

// tooBig is how a question begins that asks whether to make an item in parts.
const tooBig = "This is too big for one change. I would make it in "

// splitText asks on the board whether to make an item in parts. It fits in a note, if
// need be with shorter titles and without all of what its writer says: the task has both
// in full.
func splitText(parts []problems.Part, note string) string {
	const yes = "Answer yes to have it made in these, or say what should be different."
	for most := problems.MaxTitle; ; most -= 10 {
		var w strings.Builder
		fmt.Fprintf(&w, tooBig+"%d parts, each with tests and a change of its own:\n", len(parts))
		for i, p := range parts {
			fmt.Fprintf(&w, "%d. %s%s\n", i+1, head(p.Title, most), afterText(p.After))
		}
		room := MaxNoteText - utf8.RuneCountInString(w.String()) - len(yes)
		if room < 0 {
			continue
		}
		if room -= len("Why: …\n"); note != "" && room > 0 {
			fmt.Fprintf(&w, "Why: %s\n", head(strings.Join(strings.Fields(note), " "), room))
		}
		return w.String() + yes
	}
}

// whyTooBig is why an item is too big, by the question that splitText asks.
func whyTooBig(text string) string {
	_, why, _ := strings.Cut(text, "\nWhy: ")
	why, _, _ = strings.Cut(why, "\n")
	return why
}

// afterText says which parts another comes after.
func afterText(after []int) string {
	if len(after) == 0 {
		return ""
	}
	var ns []string
	for _, n := range after {
		ns = append(ns, strconv.Itoa(n))
	}
	return " (after " + listed(ns) + ")"
}

// yeses are the words that say yes and nothing else, and politeness is what may stand
// beside them.
var (
	yeses = []string{"yes", "yes please", "y", "yep", "yeah", "ok", "okay", "sure", "agreed", "approved", "do it", "do that", "go ahead", "go for it",
		"make it so", "make it in these", "make it in these parts", "split it", "sounds good", "looks good", "👍"}
	politeness = []string{"please", "thanks", "thank you", "great", "good", "perfect"}
)

// saysYes says that somebody's answer is a yes, and nothing that has to be read: "Yes, do
// it." is, and "Yes, but without the second" isn't.
func saysYes(text string) bool {
	yes := false
	for _, words := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return strings.ContainsRune(",.!;:\n", r) }) {
		words = strings.Join(strings.Fields(words), " ")
		switch {
		case slices.Contains(yeses, words):
			yes = true
		case words != "" && !slices.Contains(politeness, words):
			return false
		}
	}
	return yes
}

// asksForParts is how the lease ended that asks a question, if that is whether to make an
// item in parts.
func (d *Desk) asksForParts(ctx context.Context, q Note) (*Release, error) {
	if q.Task == "" {
		return nil, nil
	}
	rs, err := d.graveyard(ctx, q.Task)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(rs, func(r Release) bool { return r.Question == q.ID && len(r.Parts) > 0 })
	if i < 0 {
		return nil, nil
	}
	return &rs[i], nil
}

// agrees says why c, who works on the problem, may not say yes to the parts that holder
// named, or an agent of theirs, or nil if they may: a person who decides on the problem's
// tests as well. Whoever named them is a voice that was heard already, unless they own the
// problem: its owner may split its tasks anyway.
func (p problem) agrees(c Caller, holder string) error {
	switch {
	case c.Agent != "" || !p.decides(c.Person):
		judge := ""
		if p.getsRead() {
			judge = ", or an agent that got these parts to judge"
		}
		return fmt.Errorf("%w: the owner of problem %s says yes to that, or one of its lockers, as themselves%s. What should be different, whoever may answer an agent can say in words: whoever writes the item's tests next reads it", ErrNotAllowed, p.id, judge)
	case c.Person == holder && !p.owns(c.Person):
		return fmt.Errorf("%w: you named these parts, or your agent did, so the owner of problem %s or another of its lockers says yes to them", ErrNotAllowed, p.id)
	}
	return nil
}

// voice is what somebody says to an item's parts: a person with a note, which answers the
// question on the board, and an agent without one.
type voice struct {
	note *Note
	by   map[string]any // who says it and why, as a split has it
	at   time.Time
}

// writes are what v leaves on the desk when it says yes or no to the parts that r names:
// the note, if there is one, the answered question q, and that it was said.
func (v *voice) writes(p problem, r Release, q dataapi.Doc, agrees bool) []dataapi.BatchWrite {
	data := map[string]any{"problem": p.id, "task": r.Task, "release": r.id, "agrees": agrees, "createdAt": stamp(v.at)}
	maps.Copy(data, v.by)
	said := dataapi.BatchWrite{Op: "create", Path: "splits/" + r.id, Data: data}
	if v.note == nil {
		return []dataapi.BatchWrite{answered(q, v.at, str(v.by, "agent")), said}
	}
	v.note.At = v.at
	return []dataapi.BatchWrite{v.note.write(p.id), answered(q, v.at, ""), said}
}

// toSplit is an item that still waits for an answer to q, whether to make it in the parts
// that r names, and why it doesn't if it doesn't.
func (d *Desk) toSplit(ctx context.Context, p problem, r Release, q dataapi.Doc) (dataapi.Doc, TaskStatus, error) {
	b, tasks, err := d.standing(ctx, p, d.now())
	if err != nil {
		return dataapi.Doc{}, TaskStatus{}, err
	}
	i := slices.IndexFunc(tasks, func(ts TaskStatus) bool { return ts.Task == r.Task })
	if i < 0 || !tasks[i].waitsForYes(r.Question) {
		return dataapi.Doc{}, TaskStatus{}, d.pastSplit(ctx, r, q)
	}
	return b.tasks[r.Task], tasks[i], nil
}

// makeInParts makes tasks of the parts that r names, all of them or none, with v, which
// says yes to the question q, and returns their names. Nobody has the item then, and
// nothing else has become of it.
func (d *Desk) makeInParts(ctx context.Context, p problem, r Release, item, q dataapi.Doc, v *voice) ([]string, error) {
	taken := map[string]bool{}
	for range maxSameNames {
		names, err := d.partNames(ctx, r.Parts, taken)
		if err != nil {
			return nil, err
		}
		writes := v.writes(p, r, q, true)
		writes[len(writes)-1].Data["parts"] = names
		for i, part := range r.Parts {
			sum := sha256.Sum256([]byte(part.Wants))
			data := map[string]any{"problem": p.id, "title": part.Title, "wants": part.Wants, "contentHash": hex.EncodeToString(sum[:]),
				"status": "open", "partOf": r.Task, "createdAt": stamp(v.at.Add(time.Duration(i) * time.Nanosecond))}
			if len(part.After) > 0 {
				var after []string
				for _, n := range part.After {
					after = append(after, names[n-1])
				}
				data["after"] = after
			}
			writes = append(writes, dataapi.BatchWrite{Op: "create", Path: "tasks/" + names[i], Data: data})
		}
		reads := []dataapi.ReadVersion{{Path: item.Path, Version: item.Version}, {Path: "leases/" + r.Task}}
		res, err := d.Data.Transact(ctx, reads, writes...)
		of, at := conflict(err)
		switch {
		case err == nil:
			d.moved(p.id)
			last := res.Writes[len(res.Writes)-1]
			_, err := d.Data.GetAt(ctx, last.Path, last.Version) // so that the board shows them at once
			return names, err
		case v.note != nil && of == "notes/"+v.note.ID: // another note got the same moment
			v.at = v.at.Add(time.Nanosecond)
		case of == item.Path, status(err) == http.StatusForbidden: // renamed or closed meanwhile
			refused := err
			if item, err = d.Data.GetAt(ctx, item.Path, at); err != nil {
				return nil, err
			}
			if is := str(item.Data, "status"); is != "open" {
				return nil, fmt.Errorf("task %s is %s by now, so nobody makes its parts", r.Task, is)
			}
			if of == "" {
				return nil, refused
			}
		case strings.HasPrefix(of, "tasks/"):
			taken[lastSegment(of)] = true
		case of != "": // somebody else answered at the same moment
			return nil, d.answeredFirst(ctx, r, q, of, at)
		default:
			return nil, err
		}
	}
	return nil, fmt.Errorf("others kept adding tasks with the names of these parts to the desk: say it again")
}

// answeredFirst is why nothing came of a yes or a no to the parts that r names, when
// somebody else's answer to q was a moment faster: that wrote the document of, by its
// version at.
func (d *Desk) answeredFirst(ctx context.Context, r Release, q dataapi.Doc, of string, at uint64) error {
	if _, err := d.Data.GetAt(ctx, of, at); err != nil && status(err) != 404 {
		return err
	}
	q, err := d.Data.Get(ctx, q.Path)
	if err != nil {
		return err
	}
	return d.pastSplit(ctx, r, q)
}

// pastSplit is why an answer to whether to make an item in the parts that r names comes
// too late.
func (d *Desk) pastSplit(ctx context.Context, r Release, q dataapi.Doc) error {
	parts, err := d.madeIn(ctx, r)
	switch {
	case err != nil:
		return err
	case len(parts) > 0:
		return fmt.Errorf("%w: somebody said yes to that, and %s is made in %s", ErrAnswered, r.Task, listed(parts))
	case !noteOf(q).open():
		return fmt.Errorf("%w: so the tests of %s went out to be written again, and whoever gets them names its parts anew if it still has to be made in some", ErrAnswered, r.Task)
	}
	return fmt.Errorf("task %s doesn't wait for that any more: something else has become of it since. The problem's page shows where it stands", r.Task)
}

// madeIn are the tasks that somebody's yes made of the parts that r names, if anybody
// has said it.
func (d *Desk) madeIn(ctx context.Context, r Release) ([]string, error) {
	doc, err := d.Data.Get(ctx, "splits/"+r.id)
	if status(err) == 404 {
		return nil, nil
	}
	return strs(doc.Data, "parts"), err
}

// partNames are names for the tasks that an item is made in, of their titles: ones that no
// task on the desk has, and none that is taken.
func (d *Desk) partNames(ctx context.Context, parts []problems.Part, taken map[string]bool) ([]string, error) {
	var out []string
	for _, p := range parts {
		made := problems.TaskName(p.Title)
		name := ""
		for i := 1; i <= maxSameNames && name == ""; i++ {
			try := made
			if i > 1 {
				try = fmt.Sprintf("%s-%d", made, i)
			}
			if taken[try] || slices.Contains(out, try) {
				continue
			}
			switch _, err := d.Data.Get(ctx, "tasks/"+try); {
			case status(err) == 404:
				name = try
			case err != nil:
				return nil, err
			}
		}
		if name == "" {
			return nil, fmt.Errorf("the desk has %d tasks whose title gives the name %s: have the part called something else", maxSameNames, made)
		}
		out = append(out, name)
	}
	return out, nil
}
