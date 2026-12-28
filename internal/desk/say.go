package desk

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
	"github.com/ns-consult/flyerbase/internal/query"
)

// What people and agents say to each other (#661). An agent that needs to know
// something asks on the problem's board, where it is among what needs a person
// until somebody answers, so that nobody has to carry its words to a person and
// the answer back. Whoever works on the problem can leave a note there as well.
// Everything that is said is there for whoever reads the problem.

// MaxNoteText is the most characters a note may have, as the contracts allow.
const MaxNoteText = 1000

const (
	// maxNotes is how many notes the status feed has, the newest ones. It also
	// has every question that is open.
	maxNotes = 50
	// maxSaid is how many notes the desk takes from one agent on a problem
	// within an hour, and maxAsked how many of its questions can be open at
	// once: one that runs wild doesn't bury what the others say.
	maxSaid  = 20
	maxAsked = 5
)

// ErrTooMany means that an agent has said as much as the desk takes from it for
// now.
var ErrTooMany = errors.New("too many notes")

// Note is something that a person or an agent said on a problem's board.
type Note struct {
	ID string `json:"id"`
	// Holder is who said it, with Agent if an agent did, as on a lease.
	Holder string `json:"holder"`
	Agent  string `json:"agent,omitempty"`
	Model  string `json:"model,omitempty"`
	Seat   string `json:"seat"`
	// Task is the task that it is about, if it is about one.
	Task string `json:"task,omitempty"`
	Text string `json:"text"`
	// Question says that it asks something, and Answered when somebody answered
	// that for the first time, or closed it. ClosedBy is who closed it without
	// an answer: a person, or an agent by its own name.
	Question bool      `json:"question,omitempty"`
	Answered time.Time `json:"answered,omitzero"`
	ClosedBy string    `json:"closedBy,omitempty"`
	// Answers is the question that it answers.
	Answers string `json:"answers,omitempty"`
	// To is the agent that it is for, by the id that the status feed gives it,
	// and Read when that agent got it. An answer is for the agent that asked.
	To   string    `json:"to,omitempty"`
	Read time.Time `json:"read,omitzero"`
	At   time.Time `json:"at"`
	// Angle says that it is how a person would break the task (angles.go), and Name what
	// they want to be called on the board.
	Angle bool   `json:"angle,omitempty"`
	Name  string `json:"name,omitempty"`
}

// open says that it asks something that nobody has answered or closed yet.
func (n Note) open() bool { return n.Question && n.Answered.IsZero() }

// by says that c said it.
func (n Note) by(c Caller) bool { return n.Holder == c.holder() && n.Agent == c.Agent }

// changed is when something about it last changed.
func (n Note) changed() time.Time { return latest(n.At, latest(n.Answered, n.Read)) }

func noteOf(doc dataapi.Doc) Note {
	m := doc.Data
	question, _ := m["question"].(bool)
	angle, _ := m["angle"].(bool)
	return Note{ID: lastSegment(doc.Path), Holder: str(m, "holder"), Agent: str(m, "agent"), Model: str(m, "model"),
		Seat: seatOf(str(m, "holder"), str(m, "agent")), Task: str(m, "task"), Text: str(m, "text"),
		Question: question, Answered: timeOf(m, "answeredAt"), ClosedBy: str(m, "closedBy"),
		Answers: str(m, "answers"), To: str(m, "to"), Read: timeOf(m, "readAt"), At: timeOf(m, "createdAt"),
		Angle: angle, Name: str(m, "name")}
}

// Saying is what somebody has to say on a problem's board. It is a note for
// everyone who works on the problem, unless it is a question, answers one, or
// is for one of the problem's agents.
type Saying struct {
	Text string
	// Task is the task that it is about, if any. An answer is about what the
	// question is about.
	Task string
	// Question says that it needs an answer.
	Question bool
	// Answers is the question that it answers, by the note's id, and To the
	// agent that it is for, by the id that the status feed gives it.
	Answers string
	To      string
	// Angle says that it is how a person would break the task, in one sentence, and
	// Name what they want to be called beside it.
	Angle bool
	Name  string
}

// Said is a note on the board.
type Said struct {
	Note
	// New says that this call put it there, or closed it. It was so already
	// otherwise.
	New bool `json:"new,omitempty"`
	// Parts are the tasks that an item is made in now, if this said yes to that.
	Parts []string `json:"parts,omitempty"`
}

// secrets are what a note never needs and nobody should be able to read: notes
// stay as they are, and on a public problem anyone reads them.
var secrets = []struct {
	what string
	re   *regexp.Regexp
}{
	{"a private key", regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY`)},
	{"a GitHub token", regexp.MustCompile(`\b(gh[opsur]_[0-9A-Za-z]{30,}|github_pat_[0-9A-Za-z_]{30,})`)},
	{"an API key", regexp.MustCompile(`\b(sk-[0-9A-Za-z_-]{20,}|AIza[0-9A-Za-z_-]{30,}|AKIA[0-9A-Z]{16}\b|xox[abeoprs]-[0-9A-Za-z-]{10,})`)},
	{"an access token", regexp.MustCompile(`\b(eyJ[0-9A-Za-z_-]{10,}\.eyJ[0-9A-Za-z_-]{10,}\.|ya29\.[0-9A-Za-z_-]{20,})`)},
}

// CheckNote is a note's text as the desk records it, without the spaces around
// it, or why the desk refuses it.
func CheckNote(text string) (string, error) {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	switch n := utf8.RuneCountInString(text); {
	case n == 0:
		return "", errors.New("the note is empty: say in a few plain sentences what you have to say")
	case n > MaxNoteText:
		return "", fmt.Errorf("the note has %d characters: keep it to %d", n, MaxNoteText)
	case !utf8.ValidString(text):
		return "", errors.New("the note isn't UTF-8 text")
	case problems.Hides(text):
		return "", errors.New("the note has a control character or an invisible one, which nobody would see")
	}
	if what := secretIn(text); what != "" {
		return "", fmt.Errorf("the note looks as if it had %s in it, which everyone who reads the problem would see, and nobody can take a note back: leave it out", what)
	}
	return text, nil
}

// secretIn says what a text has in it that nobody should be able to read, by its looks, or
// "".
func secretIn(text string) string {
	for _, s := range secrets {
		if s.re.MatchString(text) {
			return s.what
		}
	}
	return ""
}

// Say puts what c has to say on a problem's board, if c works on the problem.
// Who answers an agent's question or writes to an agent speaks to a program
// that acts on it, so only those do whom it has to heed: the problem's owner,
// the person whom it works for, another agent of either, and the problem's
// house agents. An agent doesn't answer itself. The same words again within an
// hour, about the same, are the same note, so a call whose answer was lost can
// be repeated, and a question stays the same one for as long as it is open.
//
// A plain yes to the question whether to make an item in parts makes those, if c may
// say it (agrees). Any other answer to it is one like all others.
func (d *Desk) Say(ctx context.Context, c Caller, problemID string, s Saying) (Said, error) {
	text, err := CheckNote(s.Text)
	if err != nil {
		return Said{}, err
	}
	switch {
	case s.Angle && (s.Question || s.Answers != "" || s.To != ""):
		return Said{}, errors.New("how you would break a task is a note by itself, for whoever tries it next: leave out the question, the answer and whom it is for")
	case s.Name != "" && !s.Angle:
		return Said{}, errors.New("a name goes with how you would break a task, and with nothing else")
	case s.Answers != "" && s.To != "":
		return Said{}, errors.New("an answer goes to whoever asked: leave out whom it is for")
	case s.Answers != "" && s.Question:
		return Said{}, errors.New("an answer can't be a question as well: answer, and ask in a note of its own")
	}
	p, err := d.member(ctx, c, problemID)
	if err != nil {
		return Said{}, err
	}
	if s.Angle {
		if s.Text, err = CheckAngle(s.Text); err != nil {
			return Said{}, err
		}
		if s.Name != "" {
			if s.Name, err = checkOneLine(s.Name, maxAngleName, "your name"); err != nil {
				return Said{}, err
			}
		}
		if err := d.checkAngle(ctx, p, c, s); err != nil {
			return Said{}, err
		}
	}
	n := Note{Angle: s.Angle, Name: s.Name, Holder: c.holder(), Agent: c.Agent, Model: c.Model, Seat: seatOf(c.holder(), c.Agent), Task: s.Task, Text: text,
		Question: s.Question, Answers: s.Answers, To: s.To, At: d.now()}
	var asked *dataapi.Doc // the question that it answers, if that is open
	var yes *Release       // to the parts that this names
	var to dataapi.Doc     // the question that it says yes to
	if s.Answers != "" {
		q, err := d.question(ctx, p, s.Answers, 0)
		if err != nil {
			return Said{}, err
		}
		of := noteOf(q)
		if saysYes(text) {
			if yes, err = d.asksForParts(ctx, of); err != nil {
				return Said{}, err
			}
			to = q
		}
		may := p.answers(c, of)
		if yes != nil {
			may = p.agrees(c, yes.Holder)
		}
		if may != nil {
			return Said{}, may
		}
		if s.Task != "" && s.Task != of.Task {
			return Said{}, fmt.Errorf("question %s isn't about task %s: leave the task out, and the answer is about what the question is about", s.Answers, s.Task)
		}
		if n.Task = of.Task; of.Agent != "" {
			n.To = presenceID(p.id, of.Holder, of.Agent)
		}
		if of.open() {
			asked = &q
		}
		if !n.At.After(of.At) { // another desk's clock, which is ahead of this one's
			n.At = of.At.Add(time.Nanosecond)
		}
	}
	if s.To != "" {
		if err := d.mayWriteTo(ctx, p, c, s.To); err != nil {
			return Said{}, err
		}
	}
	if s.Task != "" && s.Answers == "" {
		if t, err := d.Data.Get(ctx, "tasks/"+s.Task); status(err) == 404 || err == nil && str(t.Data, "problem") != p.id {
			return Said{}, fmt.Errorf("problem %s has no task %s", p.id, s.Task)
		} else if err != nil {
			return Said{}, err
		}
	}
	if same, err := d.saidBefore(ctx, p, c, n); err != nil || same != nil {
		if err != nil {
			return Said{}, err
		}
		out := Said{Note: *same}
		if yes != nil {
			out.Parts, err = d.madeIn(ctx, *yes)
		}
		return out, err
	}
	if yes == nil {
		return d.say(ctx, p, n, asked)
	}
	item, _, err := d.toSplit(ctx, p, *yes, to)
	if err != nil {
		return Said{}, err
	}
	parts, err := d.makeInParts(ctx, p, *yes, item, to, &voice{note: &n, by: map[string]any{"person": n.Holder}, at: n.At})
	if err != nil {
		return Said{}, err
	}
	return Said{Note: n, New: true, Parts: parts}, nil
}

// write is what puts a note on a problem's board. It gives the note its id.
func (n *Note) write(problemID string) dataapi.BatchWrite {
	n.ID = problemID + "-" + strconv.FormatInt(n.At.UnixNano(), 10)
	data := map[string]any{"problem": problemID, "holder": n.Holder, "text": n.Text, "createdAt": stamp(n.At)}
	for k, v := range map[string]string{"agent": n.Agent, "model": n.Model, "task": n.Task, "answers": n.Answers, "to": n.To, "name": n.Name} {
		if v != "" {
			data[k] = v
		}
	}
	if n.Question {
		data["question"], data["open"] = true, true
	}
	if n.Angle {
		data["angle"] = true
	}
	return dataapi.BatchWrite{Op: "create", Path: "notes/" + n.ID, Data: data}
}

// say writes a note, and with it that it answers a question that was open.
func (d *Desk) say(ctx context.Context, p problem, n Note, asked *dataapi.Doc) (Said, error) {
	for range tries {
		w := n.write(p.id)
		path, writes := w.Path, []dataapi.BatchWrite{w}
		if asked != nil {
			w := answered(*asked, n.At, "")
			if n.Agent != "" && noteOf(*asked).To == presenceID(p.id, n.Holder, n.Agent) && noteOf(*asked).Read.IsZero() {
				// Whoever was asked has read it, wherever that was.
				w.Data["readAt"], w.UpdateMask = stamp(n.At), append(w.UpdateMask, "readAt")
			}
			writes = append(writes, w)
		}
		res, err := d.Data.Commit(ctx, writes...)
		of, v := conflict(err)
		switch {
		case err == nil:
			d.moved(p.id)
			return Said{Note: n, New: true}, d.shows(ctx, path, res)
		case of == path: // another note got the same moment
			n.At = n.At.Add(time.Nanosecond)
		case asked != nil && of == asked.Path: // somebody else answered or closed it meanwhile
			q, err := d.question(ctx, p, lastSegment(of), v)
			if err != nil {
				return Said{}, err
			}
			if asked = &q; !noteOf(q).open() {
				asked = nil
			}
		default:
			return Said{}, err
		}
	}
	return Said{}, errors.New("others wrote at the same moment: send it again")
}

// answered is the write that a question was answered at a time, or closed by
// somebody.
func answered(q dataapi.Doc, at time.Time, closedBy string) dataapi.BatchWrite {
	w := dataapi.BatchWrite{Op: "update", Path: q.Path, Data: map[string]any{"answeredAt": stamp(at)},
		UpdateMask: []string{"open", "answeredAt", "closedBy"}, IfVersion: &q.Version} // what the mask names and the data doesn't have goes
	if closedBy != "" {
		w.Data["closedBy"] = closedBy
	}
	return w
}

// CloseQuestion closes a question without an answer, as c: whoever asked it,
// the person whose agent did, or the problem's owner. One that was answered or
// closed already stays as it is.
func (d *Desk) CloseQuestion(ctx context.Context, c Caller, problemID, id string) (Said, error) {
	p, err := d.member(ctx, c, problemID)
	if err != nil {
		return Said{}, err
	}
	var at uint64
	for range tries {
		q, err := d.question(ctx, p, id, at)
		if err != nil {
			return Said{}, err
		}
		n := noteOf(q)
		if !n.by(c) && (c.Agent != "" || !p.owns(c.Person) && c.Person != n.Holder) {
			return Said{}, fmt.Errorf("%w: a question is closed by whoever asked it, by the person whom that agent works for or by the owner of problem %s", ErrNotAllowed, p.id)
		}
		if !n.open() {
			return Said{Note: n}, nil
		}
		if n.Answered, n.ClosedBy = d.now(), c.Agent; n.ClosedBy == "" {
			n.ClosedBy = c.Person
		}
		res, err := d.Data.Commit(ctx, answered(q, n.Answered, n.ClosedBy))
		if of, v := conflict(err); of == q.Path {
			at = v // answered meanwhile
			continue
		}
		if err != nil {
			return Said{}, err
		}
		d.moved(p.id)
		return Said{Note: n, New: true}, d.shows(ctx, q.Path, res)
	}
	return Said{}, fmt.Errorf("question %s kept changing; try again", id)
}

// question reads one of a problem's questions, at a version or later.
func (d *Desk) question(ctx context.Context, p problem, id string, at uint64) (dataapi.Doc, error) {
	q, err := d.Data.GetAt(ctx, "notes/"+id, at)
	if status(err) == 404 || err == nil && (str(q.Data, "problem") != p.id || !noteOf(q).Question) {
		return dataapi.Doc{}, fmt.Errorf("problem %s has no question %s: desk_status has its notes, with their ids", p.id, id)
	}
	return q, err
}

// answers says why c, who works on the problem, may not answer a question, or
// nil if they may. A person can tell for themselves what an answer is worth, so
// anyone answers a person's.
func (p problem) answers(c Caller, q Note) error {
	switch {
	case q.Agent == "":
		return nil
	case q.by(c):
		return fmt.Errorf("%w: you asked that yourself. If you know the answer by now, close the question", ErrNotAllowed)
	case q.To != "" && c.Agent != "" && q.To == presenceID(p.id, c.holder(), c.Agent), p.tells(c, q.Holder):
		return nil
	}
	return fmt.Errorf("%w: an agent's question is answered by the owner of problem %s, by the person whom the agent works for or by one of the problem's house agents", ErrNotAllowed, p.id)
}

// tells says that c, who works on the problem, may tell an agent something that
// works for holder.
func (p problem) tells(c Caller, holder string) bool {
	return c.Person == "" || p.owns(c.Person) || c.Person == holder
}

// mayWriteTo says why c may not write to one of a problem's agents, by its id,
// or nil if they may.
func (d *Desk) mayWriteTo(ctx context.Context, p problem, c Caller, id string) error {
	doc, err := d.Data.Get(ctx, "presence/"+id)
	if err != nil && status(err) != 404 {
		return err
	}
	a := presenceOf(doc)
	switch {
	case err != nil, str(doc.Data, "problem") != p.id, !p.works(a.caller()):
		return fmt.Errorf("problem %s has no agent %s: desk_status lists its agents, with their ids", p.id, id)
	case a.holder == c.holder() && a.agent == c.Agent:
		return errors.New("that is you: leave out whom it is for, and everyone reads it")
	case !p.tells(c, a.holder):
		return fmt.Errorf("%w: an agent hears from the owner of problem %s, from the person whom it works for and from the problem's house agents. Leave out whom it is for, and everyone reads it", ErrNotAllowed, p.id)
	}
	return nil
}

// saidBefore is the note that says what n does, if c wrote that a moment ago or
// asked it and waits for the answer, and otherwise why the desk takes no more
// from c for now, if it doesn't. Only an agent has a limit.
func (d *Desk) saidBefore(ctx context.Context, p problem, c Caller, n Note) (*Note, error) {
	docs, err := d.Data.Query(ctx, query.Query{Collection: "notes", Where: []query.Filter{{Field: "problem", Op: query.OpEq, Value: p.id},
		{Field: "holder", Op: query.OpEq, Value: c.holder()}, {Field: "createdAt", Op: query.OpGt, Value: stamp(n.At.Add(-time.Hour))}},
		OrderBy: []query.Order{{Field: "createdAt", Direction: "desc"}}})
	if err != nil {
		return nil, err
	}
	var mine, open []Note
	for _, doc := range docs {
		if m := noteOf(doc); m.by(c) {
			mine = append(mine, m)
		}
	}
	if n.Question {
		all, err := d.openQuestions(ctx, p.id)
		if err != nil {
			return nil, err
		}
		for _, q := range all {
			if q.by(c) {
				open = append(open, q)
			}
		}
	}
	for _, m := range slices.Concat(mine, open) {
		if m.Text == n.Text && m.Task == n.Task && m.Question == n.Question && m.Answers == n.Answers && m.To == n.To && m.Angle == n.Angle && m.ClosedBy == "" {
			return &m, nil
		}
	}
	switch {
	case c.Agent == "":
		return nil, nil
	case len(mine) >= maxSaid:
		first := mine[len(mine)-1].At
		return nil, fmt.Errorf("%w: you have written %d on problem %s within an hour, and the desk takes no more from one agent. It takes another at %s: put into that one what you have to say",
			ErrTooMany, len(mine), p.id, stamp(first.Add(time.Hour).Truncate(time.Second).Add(time.Second)))
	case len(open) >= maxAsked:
		return nil, fmt.Errorf("%w: %d of your questions on problem %s are open, and the desk takes no more from one agent. Close one that you need no answer to any more", ErrTooMany, len(open), p.id)
	}
	return nil, nil
}

// openQuestions are a problem's questions that nobody has answered or closed.
func (d *Desk) openQuestions(ctx context.Context, problemID string) ([]Note, error) {
	docs, err := d.Data.Query(ctx, query.Query{Collection: "notes", Where: []query.Filter{{Field: "problem", Op: query.OpEq, Value: problemID},
		{Field: "open", Op: query.OpEq, Value: true}}})
	if err != nil {
		return nil, err
	}
	var out []Note
	for _, doc := range docs {
		out = append(out, noteOf(doc))
	}
	return out, nil
}

// notes are what stands on a problem's board, newest first: the newest notes,
// and every question that is open.
func (d *Desk) notes(ctx context.Context, problemID string) ([]Note, error) {
	out, err := d.openQuestions(ctx, problemID)
	if err != nil {
		return nil, err
	}
	docs, err := d.Data.Page(ctx, query.Query{Collection: "notes", Where: []query.Filter{{Field: "problem", Op: query.OpEq, Value: problemID}},
		OrderBy: []query.Order{{Field: "createdAt", Direction: "desc"}}, Limit: maxNotes})
	if err != nil {
		return nil, err
	}
	for _, doc := range docs {
		n := noteOf(doc)
		if i := slices.IndexFunc(out, func(o Note) bool { return o.ID == n.ID }); i >= 0 {
			out[i] = n // read a moment later
		} else {
			out = append(out, n)
		}
	}
	slices.SortFunc(out, func(x, y Note) int {
		if c := y.At.Compare(x.At); c != 0 {
			return c
		}
		return strings.Compare(y.ID, x.ID)
	})
	return out, nil
}

// asked are the questions on a task that wait for a person, or on the problem
// as a whole for "", the one that has waited longest first: those of agents
// that haven't asked another agent.
func (b *board) asked(problemID, task string) []Attention {
	var out []Attention
	for _, n := range slices.Backward(b.notes) {
		if n.Task != task || !n.open() || n.Agent == "" || n.To != "" {
			continue
		}
		out = append(out, Attention{Reason: NeedsReply, Detail: "An agent asks: " + inShort(n.Text), Note: n.ID, Fix: answerIt(problemID, n.ID)})
	}
	return out
}

// answerIt says how a person answers a question.
func answerIt(problemID, question string) string {
	return fmt.Sprintf("Answer it on the problem's page, or with flyerbase desk say -problem %s -answers %s -text TEXT.", problemID, question)
}

// note is one of the notes on the board, or an empty one if it isn't there any
// more. Every question that is open is.
func (b *board) note(id string) Note {
	for _, n := range b.notes {
		if n.ID == id {
			return n
		}
	}
	return Note{}
}

// inShort is a note's text on one line, cut to about what a line takes.
func inShort(text string) string {
	line := strings.Join(strings.Fields(text), " ")
	if short := clip(line); short != line {
		return short + "…"
	}
	return line
}

// say puts what the caller has to say on a problem's board, or closes a
// question there.
func (s *Server) say(ctx context.Context, req *mcp.CallToolRequest, in SayIn) (Said, error) {
	c, err := s.callerWho(ctx, req, canSay, "the desk scope, or problems:read and problems:handin, problems:review, problems:spec or problems:plan, to write on a problem's board", "writes nothing on a problem's board")
	if err != nil {
		return Said{}, err
	}
	var out Said
	switch {
	case in.Closes == "":
		out, err = s.Desk.Say(ctx, c, in.Problem, Saying{Text: in.Text, Task: in.Task, Question: in.Question, Answers: in.Answers, To: in.To, Angle: in.Angle, Name: in.Name})
	case in != SayIn{Problem: in.Problem, Closes: in.Closes}:
		err = errors.New("closes goes with the problem alone: close the question, and say what else you have to say in a call of its own")
	default:
		out, err = s.Desk.CloseQuestion(ctx, c, in.Problem, in.Closes)
	}
	if err == nil {
		s.Desk.Visited(ctx, c, in.Problem, Visit{Did: DidLook})
	}
	return out, err
}
