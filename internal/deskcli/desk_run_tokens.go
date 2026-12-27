package deskcli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/claudecode"
)

// A person says once how many tokens the agents on their machine may take. The count is
// kept beside the work, so that it goes on after a restart: a command that is started again
// and again, as by the machine itself, would otherwise take them anew each time.

// piecesFile is where a run keeps what each piece of work took, one line when it begins
// and one when it ends. The later one counts.
const piecesFile = "pieces.jsonl"

// logged is a line in there.
type logged struct {
	// Piece is the name of the directory that the agent worked in, and Session the one of
	// Claude Code that it was in.
	Piece   string `json:"piece"`
	Session string `json:"session,omitempty"`
	// Began is when the machine had the work, and Ended when the agent had ended.
	Began time.Time `json:"began"`
	Ended time.Time `json:"ended,omitzero"`
	// Did is what came of it, and Tokens what it took, if that can be told.
	Did    string `json:"did,omitempty"`
	Tokens int64  `json:"tokens,omitempty"`
}

const (
	// looksEvery is how often a run looks at what the agent at work has taken so far, if it
	// has a limit to keep to.
	looksEvery = time.Minute
	// likeThese is how many of the last pieces of work say how much the next one may take.
	likeThese = 10
)

// budget is how many tokens the agents of a run may take, by what is logged.
type budget struct {
	// most is the limit, or 0 if there is none. It is for all work in the directory, or if
	// every isn't 0, for whatever ended within that long.
	most  int64
	every time.Duration
	// pieces are those that have ended, in that order.
	pieces []logged
}

// taken is what counts against the limit at this time.
func (b budget) taken(now time.Time) int64 {
	var n int64
	for _, p := range b.pieces {
		if b.every == 0 || p.Ended.After(now.Add(-b.every)) {
			n += p.Tokens
		}
	}
	return n
}

// spent says whether the agents have taken all that they may, with what the one at work took
// so far.
func (b budget) spent(now time.Time, atWork int64) bool {
	return b.most > 0 && b.taken(now)+atWork >= b.most
}

// room says whether another piece of work may begin: as much has to be left as the largest
// of the last ones took, or all of it if that is less, since an agent is stopped at the
// limit and what it did until then would be lost. If there is no room now, again is when
// there is some, or the zero time if there never is.
func (b budget) room(now time.Time) (ok bool, again time.Time) {
	if b.most == 0 {
		return true, now
	}
	needs, like := int64(1), 0
	for _, p := range slices.Backward(b.pieces) {
		if isTrial(p.Piece) {
			continue
		}
		if like++; like > likeThese {
			break
		}
		needs = max(needs, min(p.Tokens, b.most))
	}
	if b.taken(now)+needs <= b.most {
		return true, now
	}
	if b.every == 0 {
		return false, time.Time{}
	}
	for _, p := range b.pieces {
		if at := p.Ended.Add(b.every); at.After(now) && b.taken(at)+needs <= b.most {
			return false, at
		}
	}
	return true, now // which it never gets to: once the last of them is over, nothing counts
}

// words are the limit's, such as "2,000,000 tokens in any 24h".
func (b budget) words() string {
	s := count(b.most) + " tokens"
	if b.every > 0 {
		every := held(b.every)
		if whole, ok := strings.CutSuffix(every, "h0m"); ok {
			every = whole + "h"
		}
		s += " in any " + every
	}
	return s
}

// reached is why an agent is stopped in the middle of its work, once that is so.
func (b budget) reached() string {
	return "the agents had taken the " + b.words() + " that they may"
}

// took is how long an agent was at something, and what that took if anybody can tell.
func took(atIt time.Duration, tokens int64) string {
	if tokens == 0 {
		return held(atIt)
	}
	return held(atIt) + ", " + count(tokens) + " tokens"
}

// errUncounted ends a run that has a limit to keep to and can't tell what an agent took.
var errUncounted = errors.New("nobody can tell what the agent took, so this can't keep to -tokens: have the agent say that as Antigravity does with --output-format stream-json, or leave -tokens out")

// readPieces gets what earlier runs in this directory logged. A piece that began and never
// ended is one of a run that was ended with its agent, or before it. What it took until
// then counts from now on.
func (r *runner) readPieces() error {
	b, err := os.ReadFile(filepath.Join(r.dir, piecesFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	last := map[string]logged{}
	var names []string
	for line := range bytes.Lines(b) {
		var l logged
		if json.Unmarshal(line, &l) != nil || l.Piece == "" { // written by half, as the machine went off
			continue
		}
		if _, had := last[l.Piece]; !had {
			names = append(names, l.Piece)
		}
		last[l.Piece] = l
	}
	for _, name := range names {
		l := last[name]
		if l.Ended.IsZero() {
			l.Did, l.Tokens = "the run ended before the agent did", r.spent(l)
			if err := r.log(l); err != nil {
				return err
			}
			continue
		}
		r.budget.pieces = append(r.budget.pieces, l)
	}
	slices.SortStableFunc(r.budget.pieces, func(a, b logged) int { return a.Ended.Compare(b.Ended) })
	return nil
}

// log writes down that a piece of work begins, or that it has ended now if it says what came
// of it.
func (r *runner) log(l logged) error {
	if l.Did != "" {
		l.Ended = r.d.now().UTC()
		r.budget.pieces = append(r.budget.pieces, l)
	}
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(r.dir, piecesFile), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.Write(append(b, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// spent is what an agent has taken since it began, if that can be told.
func (r *runner) spent(l logged) int64 {
	n, _ := r.counted(l)
	return n
}

// counted is what an agent has taken since it began: by what Claude Code keeps of its
// session, or by what it printed. told says whether there is any of that.
func (r *runner) counted(l logged) (n int64, told bool) {
	switch {
	case !r.d.counts():
		return 0, false
	case l.Session == "":
		dir := filepath.Join(r.pieces(), l.Piece)
		n = printed(dir)
		return n, n > 0 || antigravityIn(dir).Conversation != ""
	}
	s, ok := claudecode.Current(func(name string) string {
		if name == claudecode.SessionEnv {
			return l.Session
		}
		return r.d.getenv(name)
	})
	if !ok {
		return 0, false
	}
	n, err := s.Spent(l.Began)
	return n, err == nil && s.Kept()
}

// waitsForRoom waits until the agents may take tokens again. It says no if they never may,
// or if the run is to stop.
func (r *runner) waitsForRoom() bool {
	for {
		now := r.d.now()
		ok, again := r.budget.room(now)
		if ok {
			return true
		}
		took := fmt.Sprintf("The agents took %s of the %s that they may.", count(r.budget.taken(now)), r.budget.words())
		if again.IsZero() {
			r.says("%s What is left is less than a piece of work can take, so this ends. To go on, start it with more -tokens, or with -every to have that many anew each time, such as -every 24h.", took)
			return false
		}
		r.says("%s This goes on at %s.", took, clockTime(again))
		if !r.until(again) {
			return false
		}
	}
}

// tooMuch waits until the agents have taken all the tokens that they may, with the one that
// is at work. It says no once ctx ends.
func (r *runner) tooMuch(ctx context.Context, l logged) bool {
	for r.d.sleep(ctx, looksEvery) == nil {
		if r.budget.spent(r.d.now(), r.spent(l)) {
			return true
		}
	}
	return false
}
