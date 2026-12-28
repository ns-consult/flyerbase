package deskcli

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/desk"
)

// agentLines say where each of a problem's agents is at now: what it does and
// since when, or else what it last did and when it was last at the desk.
func agentLines(as []desk.AgentStatus, now time.Time) []string {
	names := agentNames(desk.FeedAgents(as))
	var out []string
	for _, a := range as {
		line := fmt.Sprintf("  %s (%s)  ", names[a.ID], printable(strings.Join(nonEmpty(a.Seat, a.Model), ", "), false))
		if a.Doing != "" {
			line += doingWords(a.Doing, a.Task) + ", for " + held(now.Sub(a.Since))
			if !a.Until.IsZero() {
				line += ", until " + localTime(a.Until)
			}
		} else {
			line += didWords(a.Last) + " " + held(now.Sub(a.Last.At)) + " ago"
			if a.Seen.Sub(a.Last.At) >= time.Minute {
				line += ", last here " + held(now.Sub(a.Seen)) + " ago"
			}
		}
		out = append(out, line)
	}
	return out
}

// agentNames name a problem's agents, by id: one that a person runs goes by
// its client, such as claude-code, and by whose it is where two people run
// the same one.
func agentNames(as map[string]desk.FeedAgent) map[string]string {
	names, called := map[string]string{}, map[string]int{}
	for id, a := range as {
		names[id] = clientOf(a.Agent)
		called[names[id]]++
	}
	for id, name := range names {
		if called[name] > 1 && as[id].Seat != desk.SeatHouse {
			name += " of " + as[id].Holder
		}
		names[id] = printable(name, false)
	}
	return names
}

// clientOf is the client that a person runs as this agent, such as
// claude-code, or a house agent's own name.
func clientOf(agent string) string {
	client, ok := strings.CutPrefix(agent, auth.ClientPrefix)
	if !ok {
		return agent
	}
	client, _, _ = strings.Cut(client, ":")
	return client
}

// doingWords say what an agent does.
func doingWords(doing, task string) string {
	switch task = printable(task, false); doing {
	case desk.DoingTask:
		return "works on " + task
	case desk.DoingWrite:
		return "writes the tests of " + task
	case desk.DoingAttack:
		return "attacks the tests of " + task
	case desk.DoingRead:
		return "reads the change for " + task
	case desk.DoingJudge:
		return "judges the objection to the change for " + task
	case desk.DoingSplit:
		return "judges the parts that an agent would make " + task + " in"
	case desk.DoingIdea:
		return "writes a draft of an idea"
	case desk.DoingWaitTask:
		return "waits for a task"
	case desk.DoingWaitItem:
		return "waits for a task that needs tests"
	case desk.DoingWaitTests:
		return "waits for tests to attack"
	case desk.DoingWaitWork:
		return "waits for work"
	}
	return strings.Join(nonEmpty(printable(doing, false), task), " ")
}

// didWords say what an agent last did.
func didWords(v desk.LastVisit) string {
	switch task := printable(v.Task, false); v.Did {
	case desk.DidTakeTask:
		return "took " + task
	case desk.DidHandIn:
		return "handed " + task + " in"
	case desk.DidGiveBack:
		return "gave " + task + " back"
	case desk.DidLapse:
		return "lost its lease on " + task
	case desk.DidTakeItem:
		return "took " + task + " to write its tests"
	case desk.DidPublish:
		return "published tests for " + task
	case desk.DidTakeTests:
		return "took the tests of " + task + " to attack them"
	case desk.DidAttack:
		return "attacked the tests of " + task
	case desk.DidTakeChange:
		return "took the change for " + task + " to read it"
	case desk.DidRead:
		return "read the change for " + task
	case desk.DidTakeProof:
		return "took the objection to the change for " + task + " to judge it"
	case desk.DidJudge:
		return "judged the objection to the change for " + task
	case desk.DidTakeSplit:
		return "took the parts of " + task + " to judge them"
	case desk.DidSplit:
		return "judged the parts of " + task
	case desk.DidTakeIdea:
		return "took an idea to write a draft of it"
	case desk.DidDraft:
		return "wrote a draft of an idea"
	case desk.DidFindNoTask:
		return "found no task to take"
	case desk.DidFindNoItem:
		return "found no task that needs tests"
	case desk.DidFindNoTests:
		return "found no tests to attack"
	case desk.DidFindNoWork:
		return "found nothing to do"
	case desk.DidLook:
		return "looked at the board"
	default:
		return strings.Join(nonEmpty(printable(v.Did, false), task), " ")
	}
}

// printAgents prints which of f's agents started on something other than
// shown has them on, or stopped, and brings shown up to date. It passes over
// one that takes a task or is done with it: that is the task's move. The
// first word of the feed trails the desk's status a little, so of an agent
// that is on nothing by it, or was on something before since, the status
// knows more.
func (d *deskCLI) printAgents(shown map[string]desk.FeedAgent, f desk.Feed, since time.Time) error {
	names := agentNames(f.Agents)
	on := func(a desk.FeedAgent) string { return a.Doing + " " + a.Task }
	ids := slices.SortedFunc(maps.Keys(f.Agents), func(a, b string) int {
		return cmp.Or(f.Agents[a].Since.Compare(f.Agents[b].Since), cmp.Compare(a, b))
	})
	for _, id := range ids {
		now, was := f.Agents[id], shown[id]
		if on(now) == on(was) || now.Since.Before(since) {
			continue
		}
		shown[id] = now
		at, does := now.Since, doingWords(now.Doing, now.Task)
		switch {
		case now.Doing == desk.DoingTask || now.Doing == "" && was.Doing == desk.DoingTask:
			continue
		case now.Doing == "":
			at, does = d.now(), "no longer "+doingWords(was.Doing, was.Task)
		case !now.Until.IsZero():
			does += " until " + localTime(now.Until)
		}
		if _, err := fmt.Fprintf(d.stdout, "%s  %s (%s) %s\n", at.Local().Format(time.TimeOnly), names[id], printable(now.Seat, false), does); err != nil {
			return err
		}
	}
	return nil
}
