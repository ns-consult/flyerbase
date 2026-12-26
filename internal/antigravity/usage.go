// Package antigravity counts the tokens that a run of Google's Antigravity CLI has taken,
// from what the CLI prints when it runs without its interface
// (https://antigravity.google/docs/cli/headless).
//
// A count is best effort, as in package claudecode: what is printed can change with any
// release, and doesn't say whether it has the subagents in it.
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
	Usage  *usage `json:"usage"`
	Result struct {
		Usage *usage `json:"usage"`
	} `json:"result"`
	Step struct {
		Conversation string `json:"conversation_id"`
		Index        int    `json:"step_index"`
		State        string `json:"state"`
		Usage        *usage `json:"usage"`
	} `json:"step_update"`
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
	for r := bufio.NewReaderSize(printed, 1<<16); ; {
		b, err := r.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		var l line
		// The last line can be half written yet.
		if bytes.Contains(b, []byte(`"usage"`)) && json.Unmarshal(b, &l) == nil {
			whole = max(whole, l.Usage.took(), l.Result.Usage.took())
			if l.Step.State == "DONE" {
				steps[step{l.Step.Conversation, l.Step.Index}] = l.Step.Usage.took()
			}
		}
		if err != nil {
			break
		}
	}
	var n int64
	for _, s := range steps {
		n += s
	}
	return max(n, whole), nil
}

func (u *usage) took() int64 {
	if u == nil {
		return 0
	}
	return max(u.Total, 0)
}
