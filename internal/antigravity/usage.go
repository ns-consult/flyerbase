// Package antigravity reads what Google's Antigravity CLI prints when it runs without its
// interface (https://antigravity.google/docs/cli/headless): how the run went, and the tokens
// that it has taken.
//
// All of that is best effort, as in package claudecode: what is printed can change with any
// release, and a count doesn't say whether it has the subagents in it.
package antigravity

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// usage is what one answer of the model took, or a whole run. The total is what the model
// read for the first time and what it wrote, with its thoughts. What it read again from its
// cache is told beside that, and isn't in the total.
type usage struct {
	Total int64 `json:"total_tokens"`
}

// line is what is printed on one line: all of it with --output-format json, once the run
// has ended, and one thing that happened with stream-json.
type line struct {
	Event        string `json:"event"`
	Conversation string `json:"conversation_id"`
	Usage        *usage `json:"usage"`
	Result       struct {
		Response string `json:"response"`
		Error    string `json:"error"`
		Denied   []struct {
			Tool string `json:"display_name"`
		} `json:"denied_actions"`
		Usage *usage `json:"usage"`
	} `json:"result"`
	Step update `json:"step_update"`
}

// update is about one step of the agent or the model, each time that its state changes.
type update struct {
	Conversation string `json:"conversation_id"`
	Index        int    `json:"step_index"`
	State        string `json:"state"`
	Type         string `json:"step_type"`
	Tool         struct {
		Name       string `json:"name"`
		Parameters struct {
			Command string `json:"CommandLine"`
		} `json:"parameters"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	} `json:"tool_info"`
	Usage *usage `json:"usage"`
}

// Spent is how many tokens a run has taken so far, by what it printed: what the model read
// for the first time and what it wrote, without what it read again from its cache. It is 0
// if that doesn't say.
func Spent(printed io.Reader) (int64, error) {
	type step struct {
		conversation string
		index        int
	}
	steps := map[step]int64{}
	var whole int64
	err := lines(printed, func(b []byte) {
		var l line
		if !bytes.Contains(b, []byte(`"usage"`)) || json.Unmarshal(b, &l) != nil {
			return
		}
		whole = max(whole, l.Usage.took(), l.Result.Usage.took())
		if l.Step.State == "DONE" {
			steps[step{l.Step.Conversation, l.Step.Index}] = l.Step.Usage.took()
		}
	})
	var n int64
	for _, s := range steps {
		n += s
	}
	return max(n, whole), err
}

func (u *usage) took() int64 {
	if u == nil {
		return 0
	}
	return max(u.Total, 0)
}

// lines calls do for each line that was printed. The last one can be half written yet.
func lines(printed io.Reader, do func([]byte)) error {
	for r := bufio.NewReaderSize(printed, 1<<16); ; {
		b, err := r.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		do(b)
		if err != nil {
			return nil
		}
	}
}
