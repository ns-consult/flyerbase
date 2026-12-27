package antigravity

import (
	"encoding/json"
	"io"
	"strings"
)

// Run is what the CLI printed about one run with --output-format stream-json.
type Run struct {
	// Conversation is the id of what --conversation goes on with. It is empty until the
	// run has begun.
	Conversation string
	// Said is what the agent answered at the end, and Failed what the run failed with.
	Said, Failed string
	// Refused are the steps that the agent wasn't let take, the last one last.
	Refused []Step
	// Stopped is whether the run ended over that one. It would have needed somebody's yes,
	// and without the interface nobody is there to give it.
	Stopped bool
}

// Step is something that an agent was about to do.
type Step struct {
	Tool string
	// Command is what it was to run, if that is what the tool does.
	Command string
}

// denied is what the error of a step says that a rule keeps the agent from.
const denied = "Permission denied for "

// Read is what a run has printed so far.
func Read(printed io.Reader) (Run, error) {
	var run Run
	var last Step
	err := lines(printed, func(b []byte) {
		var l line
		if json.Unmarshal(b, &l) != nil {
			return
		}
		if l.Conversation != "" {
			run.Conversation = l.Conversation
		}
		if t := l.Step.Tool; t.Name != "" {
			last = Step{Tool: t.Name, Command: t.Parameters.Command}
			if l.Step.State == "ERROR" && strings.Contains(t.Error.Message, denied) {
				run.Refused = append(run.Refused, last)
			}
		}
		if l.Event != "result" {
			return
		}
		run.Said, run.Failed, run.Stopped = l.Result.Response, l.Result.Error, len(l.Result.Denied) > 0
		for _, d := range l.Result.Denied {
			if last.Tool == "" {
				last.Tool = d.Tool
			}
			run.Refused = append(run.Refused, last) // of which nothing else tells
		}
	})
	return run, err
}
