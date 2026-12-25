package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// say writes on a problem's board: a note, a question, an answer or a message
// to one of the problem's agents, as the signed-in agent, or as the person or
// the house agent whose token it takes. With -closes it says instead that a
// question needs no answer any more.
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
	closes := set.String("closes", "", "the id of a question that needs no answer any more, without a text")
	as := actingFlags(set, "say it")
	if err := parseNoArgs(set, args); err != nil {
		return err
	}
	switch {
	case *problem == "":
		return errors.New("-problem is required")
	case *closes != "" && (*text+*file+*task+*answers+*to != "" || *question):
		return errors.New("-closes closes a question and says nothing else: leave out the rest")
	case *closes == "" && (*text == "") == (*file == ""):
		return errors.New("say it with -text or -file, one of them")
	case *file == "-" && as.stdin():
		return errors.New("the text and your token can't both come from stdin: give one of them in a file")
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
		if _, err := desk.CheckNote(*text); err != nil {
			return err
		}
	}
	path, def, err := d.configPath(*cfgFlag)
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
	in := desk.SayIn{Problem: *problem, Text: *text, Task: *task, Question: *question, Answers: *answers, To: *to, Closes: *closes}
	if err := call(desk.ToolSay, in, &s); err != nil {
		if *answers != "" && as.agent() && strings.Contains(err.Error(), "you asked that yourself") {
			return fmt.Errorf("%w. If your agent asked it and you want to answer, add -token-file with your own Flyerbase token", err)
		}
		return err
	}
	if *asJSON {
		return d.printJSON(s)
	}
	id, board := printable(s.ID, false), "the board of problem "+printable(*problem, false)
	switch {
	case *closes != "" && s.New:
		_, err = fmt.Fprintf(d.stdout, "Closed question %s.\n", id)
	case *closes != "" && s.ClosedBy != "":
		_, err = fmt.Fprintf(d.stdout, "Question %s is closed already.\n", id)
	case *closes != "":
		_, err = fmt.Fprintf(d.stdout, "Question %s has an answer already.\n", id)
	case !s.New:
		_, err = fmt.Fprintf(d.stdout, "It is on %s already, as note %s.\n", board, id)
	case s.Question:
		_, err = fmt.Fprintf(d.stdout, "Asked on %s, as note %s. Once somebody has answered it, this shows the answer:\n  flyerbase desk tasks -problem %s%s\n",
			board, id, printable(*problem, false), configArg(path, def))
	case s.Answers != "":
		_, err = fmt.Fprintf(d.stdout, "Answered question %s, as note %s.\n", printable(s.Answers, false), id)
	default:
		_, err = fmt.Fprintf(d.stdout, "It is on %s now, as note %s.\n", board, id)
	}
	return err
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
