package desk

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/query"
)

// The lead's summary (#364): where a problem stands, in a few sentences
// from one of its house agents, which the status feed shows with who
// wrote it and when.

// MaxSummary is the most characters a summary may have, as the contracts
// allow.
const MaxSummary = 1000

// Summary is where a problem stands, in the words of one of its house
// agents.
type Summary struct {
	Text  string `json:"text"`
	Agent string `json:"agent"`
	// Model is the agent's model, as its token declared it.
	Model string    `json:"model,omitempty"`
	At    time.Time `json:"at"`
}

// CheckSummary is a summary's text as the desk records it, without the
// spaces around it, or why the desk refuses it.
func CheckSummary(text string) (string, error) {
	text = strings.TrimSpace(text)
	switch n := utf8.RuneCountInString(text); {
	case n == 0:
		return "", errors.New("the summary is empty: say where the problem stands in a few sentences")
	case n > MaxSummary:
		return "", fmt.Errorf("the summary has %d characters: keep it to %d", n, MaxSummary)
	}
	return text, nil
}

// Summarize records c's summary of where a problem stands, as the desk,
// once c, whose credentials as carries, has read the problem and is one
// of its house agents, whom its owner names. Whoever reads the problem
// reads the summary: on a public problem, anyone.
func (d *Desk) Summarize(ctx context.Context, as Client, c Caller, problemID, text string) (Summary, error) {
	if c.Agent == "" {
		return Summary{}, fmt.Errorf("%w: a summary comes from one of the problem's house agents", ErrNotAllowed)
	}
	text, err := CheckSummary(text)
	if err != nil {
		return Summary{}, err
	}
	pd, err := as.Get(ctx, "problems/"+problemID)
	if err != nil {
		return Summary{}, err
	}
	if !slices.Contains(problemOf(problemID, pd.Data).houseAgents, c.Agent) {
		return Summary{}, fmt.Errorf("%w: agent %s isn't one of problem %s's house agents; its owner names them", ErrNotAllowed, c.Agent, problemID)
	}
	s := Summary{Text: text, Agent: c.Agent, Model: c.Model, At: d.now()}
	data := map[string]any{"problem": problemID, "agent": s.Agent, "text": s.Text, "createdAt": stamp(s.At)}
	if s.Model != "" {
		data["model"] = s.Model
	}
	path := "summaries/" + problemID + "-" + strconv.FormatInt(s.At.UnixNano(), 10)
	res, err := d.Data.Commit(ctx, dataapi.BatchWrite{Op: "create", Path: path, Data: data})
	if p, _ := conflict(err); p == path {
		return Summary{}, fmt.Errorf("another summary of problem %s was written at the same moment: send yours again", problemID)
	}
	if err != nil {
		return Summary{}, err
	}
	// Wait for the projection to show the summary, so the feed shows it
	// at once. It is recorded either way.
	if len(res.Writes) > 0 {
		_, _ = d.Data.GetAt(ctx, path, res.Writes[0].Version)
	}
	return s, nil
}

// summary is the newest summary of a problem by an agent that is still
// one of its house agents, if there is one: an owner who takes an agent
// off the problem takes its summaries off the feed too.
func (d *Desk) summary(ctx context.Context, p problem) (*Summary, error) {
	var newest *Summary
	for agents := range slices.Chunk(p.houseAgents, query.MaxInValues) {
		docs, err := d.Data.Page(ctx, query.Query{Collection: "summaries",
			Where:   []query.Filter{{Field: "problem", Op: query.OpEq, Value: p.id}, {Field: "agent", Op: query.OpIn, Value: agents}},
			OrderBy: []query.Order{{Field: "createdAt", Direction: "desc"}}, Limit: 1})
		if err != nil {
			return nil, err
		}
		if len(docs) == 0 {
			continue
		}
		m := docs[0].Data
		s := Summary{Text: str(m, "text"), Agent: str(m, "agent"), Model: str(m, "model"), At: timeOf(m, "createdAt")}
		if newest == nil || s.At.After(newest.At) {
			newest = &s
		}
	}
	return newest, nil
}
