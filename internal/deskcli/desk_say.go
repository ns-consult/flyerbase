package deskcli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// say writes on a problem's board: a note, a question, an answer or a message
// to one of the problem's agents, as the signed-in agent, or as the person or
// the house agent whose token it takes. With -wait it stays until a question has
// its answer. With -closes it says instead that a question needs none any more.
func (d *deskCLI) say(args []string) error {
	set, cfgFlag := d.flags("say")
	asJSON := set.Bool("json", false, "print the desk's answer as JSON")
	problem := set.String("problem", "", "the problem")
	text := set.String("text", "", "what you have to say, in a few sentences")
	file := set.String("file", "", "read the text from this file, or from standard input for -")
	task := set.String("task", "", "the task that it is about, if it is about one")
	question := set.Bool("question", false, "it needs an answer")
	answers := set.String("answers", "", "the id of the question that it answers")
	to := set.String("to", "", "the one of the problem's agents that it is for, by the name that tasks shows, or by its id")
	angle := set.Bool("angle", false, "it is how you would break the task, in one sentence, for the next agent to try. For people, so give your token as well")
	name := set.String("name", "", "with -angle, what you want to be called beside it, where everyone who can read the problem sees it")
	closes := set.String("closes", "", "the id of a question that needs no answer any more, without a text")
	wait := set.Duration("wait", 0, "with -question, wait up to this long for the answer")
	as := actingFlags(set, "say it")
	if err := parseNoArgs(set, args); err != nil {
		return err
	}
	switch {
	case *problem == "":
		return errors.New("-problem is required")
	case *closes != "" && (*text+*file+*task+*answers+*to+*name != "" || *question || *angle):
		return errors.New("-closes closes a question and says nothing else: leave out the rest")
	case *angle && *task == "":
		return errors.New("-angle needs the task that you would break, with -task")
	case *angle && as.agent():
		return errors.New("only a person says how they would break a task: add -token-file with your own Flyerbase token")
	case *name != "" && !*angle:
		return errors.New("-name goes with -angle")
	case *closes == "" && (*text == "") == (*file == ""):
		return errors.New("say it with -text or -file, one of them")
	case *file == "-" && as.stdin():
		return errors.New("the text and your token can't both come from stdin: give one of them in a file")
	case *wait != 0 && !*question:
		return errors.New("-wait waits for the answer to a question: give -question as well")
	case *wait != 0 && !as.agent():
		return errors.New("-wait is for your signed-in agent: without it, tasks shows the answer")
	}
	if err := as.check(); err != nil {
		return err
	}
	if *file != "" {
		b, err := d.readText(*file)
		if err != nil {
			return err
		}
		*text = string(b)
	}
	if *closes == "" {
		// Check here what the desk checks: a mistake costs no round trip, and
		// what looks like a key doesn't leave this machine.
		check := desk.CheckNote
		if *angle {
			check = desk.CheckAngle
		}
		if _, err := check(*text); err != nil {
			return err
		}
	}
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	call, err := d.caller(ctx, as, path)
	if err != nil {
		return err
	}
	if *to != "" {
		var st desk.Status
		if err := call(desk.ToolStatus, desk.ProblemIn{Problem: *problem}, &st); err != nil {
			return err
		}
		if *to, err = agentCalled(st.Agents, *to); err != nil {
			return err
		}
	}
	var s desk.Said
	in := desk.SayIn{Problem: *problem, Text: *text, Task: *task, Question: *question, Answers: *answers, To: *to, Angle: *angle, Name: *name, Closes: *closes}
	if err := call(desk.ToolSay, in, &s); err != nil {
		if *answers != "" && as.agent() && strings.Contains(err.Error(), "you asked that yourself") {
			return fmt.Errorf("%w. If your agent asked it and you want to answer, add -token-file with your own Flyerbase token", err)
		}
		return err
	}
	if *asJSON {
		err = d.printJSON(s)
	} else {
		err = d.printSaid(s, *problem, *closes != "", *wait > 0)
	}
	if err != nil || *wait <= 0 {
		return err
	}
	return d.awaitAnswer(path, *problem, s, *wait)
}

// printSaid says what became of what somebody had to say on a problem's board.
func (d *deskCLI) printSaid(s desk.Said, problem string, closed, waits bool) error {
	id, board := printable(s.ID, false), "the board of problem "+printable(problem, false)
	inParts := ""
	if len(s.Parts) > 0 {
		inParts = fmt.Sprintf(" Task %s is made in %d parts now, and each is a task of its own: %s.", printable(s.Task, false), len(s.Parts), printable(listed(s.Parts), false))
	}
	var err error
	switch {
	case closed && s.New:
		_, err = fmt.Fprintf(d.stdout, "Closed question %s.\n", id)
	case closed && s.ClosedBy != "":
		_, err = fmt.Fprintf(d.stdout, "Question %s is closed already.\n", id)
	case closed:
		_, err = fmt.Fprintf(d.stdout, "Question %s has an answer already.\n", id)
	case !s.New:
		_, err = fmt.Fprintf(d.stdout, "It is on %s already, as note %s.%s\n", board, id, inParts)
	case s.Question && waits:
		_, err = fmt.Fprintf(d.stdout, "Asked on %s, as note %s.\n", board, id)
	case s.Question:
		_, err = fmt.Fprintf(d.stdout, "Asked on %s, as note %s. The answer comes by itself with something that you ask the desk about this problem later on. Until then, go on with what doesn't depend on it.\n", board, id)
	case s.Angle:
		_, err = fmt.Fprintf(d.stdout, "It is on %s now, as note %s. The next agent that attacks the tests of task %s tries it or, once those are locked, the one that reads its change.\n", board, id, printable(s.Task, false))
	case s.Answers != "":
		_, err = fmt.Fprintf(d.stdout, "Answered question %s, as note %s.%s\n", printable(s.Answers, false), id, inParts)
	default:
		_, err = fmt.Fprintf(d.stdout, "It is on %s now, as note %s.\n", board, id)
	}
	return err
}

// errNoAnswer means that nobody has answered a question yet.
var errNoAnswer = errors.New("no answer yet")

// awaitAnswer stays until somebody has answered a question of the agent's, or
// closed it, for up to wait. The answer comes as whatever somebody says to the
// agent does, and anything else that comes ends the wait as well.
func (d *deskCLI) awaitAnswer(path, problem string, q desk.Said, wait time.Duration) error {
	ctx, stop := d.interrupted()
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	id := printable(q.ID, false)
	none := fmt.Errorf("%w to question %s, which stays on the board", errNoAnswer, id)
	moved := d.moves(ctx, path, "", problem, func(string, desk.FeedTask) bool { return false })
	for first := true; ; first = false {
		st, err := d.board(path, problem)
		if err != nil && !unanswered(err) {
			return err
		}
		// One that was there already may have its answer at once.
		if said := d.becameOf(q.ID, st); err == nil && said != "" {
			_, err := fmt.Fprint(d.stderr, said)
			return err
		}
		if len(d.heard) > 0 {
			return d.waitEnds(none)
		}
		if first {
			_, _ = fmt.Fprintf(d.stderr, "Waiting for the answer until %s.\n", localTime(d.now().Add(wait)))
		}
		if d.restUntil(ctx, &moved, err) {
			return none
		}
	}
}

// board reads a problem's status for an agent that waits, with what somebody
// said to it. It takes its own time, not the wait's: what comes with an answer
// that is lost doesn't come again.
func (d *deskCLI) board(path, problem string) (st desk.Status, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), callTime)
	defer cancel()
	err = d.callDesk(ctx, path, "", desk.ToolStatus, desk.ProblemIn{Problem: problem}, &st)
	return st, err
}

// becameOf says what became of a question of the agent's that needs no answer
// any more, going by the problem's status and by what somebody said to the
// agent, or "" while it does.
func (d *deskCLI) becameOf(id string, st desk.Status) string {
	named := printable(id, false)
	if slices.ContainsFunc(d.heard, func(m desk.Message) bool { return m.Answers == id }) {
		return "That answers your question " + named + ".\n"
	}
	var about []desk.Note
	for _, n := range st.Notes {
		switch {
		case n.ID == id && n.Question && n.Answered.IsZero():
			return ""
		case n.ID == id && n.ClosedBy != "":
			return "Somebody closed your question " + named + " without an answer.\n"
		case n.ID == id, n.Answers == id:
			about = append(about, n)
		}
	}
	if len(about) == 0 {
		return "Your question " + named + " isn't open any more, and has made way for newer notes on the board.\n"
	}
	return "Your question " + named + " has an answer, which came with something else that you asked the desk:\n" +
		strings.Join(noteLines(about, st.Agents, st.At), "\n") + "\n"
}

// agentCalled is the id of the one of a problem's agents that has this id, or
// goes by this name in tasks.
func agentCalled(as []desk.AgentStatus, called string) (string, error) {
	names := agentNames(desk.FeedAgents(as))
	if _, ok := names[called]; ok {
		return called, nil
	}
	var all []string
	for _, a := range as {
		if names[a.ID] == called {
			return a.ID, nil
		}
		all = append(all, names[a.ID])
	}
	if len(all) == 0 {
		return "", errors.New("the problem has no agents yet, so leave out -to")
	}
	return "", fmt.Errorf("the problem has no agent %s, but %s", printable(called, false), strings.Join(all, ", "))
}

// maxNotes is how many notes the list of tasks shows, the newest ones, beside
// every question that is open. -json shows more.
const maxNotes = 5

// noteLines say what stands on a problem's board at now, newest first: who
// said it, to whom and about what, how long ago, and what they said.
func noteLines(notes []desk.Note, as []desk.AgentStatus, now time.Time) []string {
	names := agentNames(desk.FeedAgents(as))
	ids := map[string]string{} // an agent of a person's -> its id
	for _, a := range as {
		ids[a.Holder+" "+a.Agent] = a.ID
	}
	who := func(holder, agent string) string {
		if agent == "" {
			return printable(holder, false)
		}
		return cmpOr(names[ids[holder+" "+agent]], printable(clientOf(agent), false))
	}
	byID := map[string]desk.Note{}
	for _, n := range notes {
		byID[n.ID] = n
	}
	var out []string
	left := 0
	for i, n := range notes {
		open := n.Question && n.Answered.IsZero()
		if i >= maxNotes && !open {
			left++
			continue
		}
		line := "  " + who(n.Holder, n.Agent)
		toOne := cmpOr(names[n.To], "an agent")
		switch asker, known := byID[n.Answers]; {
		case n.Question && n.To != "":
			line += " asked " + toOne
		case n.Question:
			line += " asked"
		case n.Answers != "" && known:
			line += " answered " + who(asker.Holder, asker.Agent)
		case n.Answers != "":
			line += " answered a question"
		case n.To != "":
			line += " wrote to " + toOne
		default:
			line += " wrote"
		}
		if n.Task != "" {
			line += ", about " + printable(n.Task, false)
		}
		line += ", " + held(now.Sub(n.At)) + " ago"
		switch {
		case open:
			line += ", and has no answer yet (question " + printable(n.ID, false) + ")"
		case n.ClosedBy != "":
			line += ", and needs no answer any more"
		}
		out = append(out, line+":", "      "+strings.ReplaceAll(printable(n.Text, true), "\n", "\n      "))
	}
	if left > 0 {
		out = append(out, fmt.Sprintf("  and %d more, which -json shows", left))
	}
	return out
}
