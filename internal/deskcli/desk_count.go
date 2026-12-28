package deskcli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/antigravity"
	"github.com/ns-consult/flyerbase/internal/claudecode"
	"github.com/ns-consult/flyerbase/internal/desk"
)

// An agent can seldom tell what a piece of work took it, and a budget is only as good as
// the counts that go against it. So these commands count for it where they can: Claude Code
// keeps what a session took on this machine, and what Antigravity prints as it works says
// so, too, for an agent that flyerbase desk run started. Only the number goes to the desk,
// and nothing fails for a count that can't be had.

// atWork is the pieces of work that this machine's agent got from the desk, and that it
// hasn't said it is through with. It is kept beside the agent's tokens, in a file of its
// own.
type atWork struct {
	Work map[string]piece `json:"work"`
}

// piece is since when the agent has a piece of work, and in which sessions it was at it.
type piece struct {
	Since    time.Time `json:"since"`
	Sessions []string  `json:"sessions"`
	// Lease is when its lease on a task began. Another one on the same task is new work.
	Lease time.Time `json:"lease,omitzero"`
}

// maxAtWork is how many pieces of work the file keeps, the newest.
const maxAtWork = 50

// sameWork is how long after an agent got a piece of work that has no lease, such as a
// change to read, it still goes on with it when it gets that again. After that it had
// dropped it, and did other things meanwhile.
const sameWork = desk.DefaultMaxHold

// writesWithin is how long Claude Code may take to write down an answer of the model, such
// as the one that runs this command. It writes several times a second.
const writesWithin = 250 * time.Millisecond

// What the file calls them. On a task the agent makes the change or writes the tests, but
// has only one lease at a time.
func onTask(task string) string      { return "task " + task }
func onAttack(spec string) string    { return "attack " + spec }
func onChange(handin string) string  { return "read " + handin }
func onObjection(spec string) string { return "judge " + spec }
func onSplit(split string) string    { return "split " + split }
func onIdea(idea string) string      { return "idea " + idea }

func atWorkPath(config string) string {
	return strings.TrimSuffix(config, filepath.Ext(config)) + ".work.json"
}

func loadAtWork(config string) atWork {
	var w atWork
	if b, err := os.ReadFile(atWorkPath(config)); err != nil || json.Unmarshal(b, &w) != nil || w.Work == nil {
		w.Work = map[string]piece{}
	}
	return w
}

func (w atWork) save(config string) {
	for len(w.Work) > maxAtWork {
		oldest := ""
		for id, p := range w.Work {
			if oldest == "" || p.Since.Before(w.Work[oldest].Since) {
				oldest = id
			}
		}
		delete(w.Work, oldest)
	}
	if b, err := json.MarshalIndent(w, "", "  "); err == nil {
		_ = writePrivate(atWorkPath(config), b) // or else there is no count
	}
}

// counts says whether these commands may count what an agent takes. Its person can switch
// that off.
func (d *deskCLI) counts() bool { return d.getenv("FLYERBASE_DESK_COUNT") != "off" }

// session is the one of Claude Code that the agent runs this command in, if its tokens can
// be counted.
func (d *deskCLI) session() (claudecode.Session, bool) {
	if !d.counts() {
		return claudecode.Session{}, false
	}
	return claudecode.Current(d.getenv)
}

// printed is what an agent has taken so far by what it printed in this directory, where
// flyerbase desk run started it for one piece of work. It is 0 if that doesn't say.
func printed(dir string) int64 {
	var all []io.Reader
	for _, name := range outputs(dir) {
		f, err := os.Open(name)
		if err != nil {
			return 0
		}
		defer func() { _ = f.Close() }()
		all = append(all, f, strings.NewReader("\n")) // since the last line can be half written
	}
	n, err := antigravity.Spent(io.MultiReader(all...))
	if err != nil {
		return 0
	}
	return n
}

// got notes that the agent has a piece of work from now on, and when its lease on that
// began, if there is one.
func (d *deskCLI) got(config, work string, lease time.Time) {
	if s, ok := d.session(); ok {
		d.note(config, work, lease, s.ID)
	}
}

// note puts a piece of work on the list of this machine, with the sessions that the agent
// is at it in, as far as they are known. If it goes on with the same, as after a restart,
// nothing starts anew.
func (d *deskCLI) note(config, work string, lease time.Time, sessions ...string) {
	w := loadAtWork(config)
	p, had := w.Work[work]
	if !had || !p.Lease.Equal(lease) || lease.IsZero() && d.now().Sub(p.Since) > sameWork {
		p = piece{Since: d.now(), Lease: lease}
	}
	for _, s := range sessions {
		if !slices.Contains(p.Sessions, s) {
			p.Sessions = append(p.Sessions, s)
		}
	}
	w.Work[work] = p
	w.save(config)
}

// took is how many tokens a piece of work has taken the agent so far: what it says, or else
// what its sessions took since it got that. It is 0 if nobody can tell.
func (d *deskCLI) took(config, work string, says int64) int64 {
	if says != 0 || !d.counts() {
		return says
	}
	s, ok := d.session()
	if !ok {
		if dir := d.getenv(pieceEnv); dir != "" {
			return min(printed(dir), desk.MaxAttemptTokens)
		}
		return 0
	}
	w := loadAtWork(config)
	p, had := w.Work[work]
	if !had {
		return 0
	}
	if !slices.Contains(p.Sessions, s.ID) { // it goes on with it in another one
		p.Sessions = append(p.Sessions, s.ID)
		w.Work[work] = p
		w.save(config)
	}
	n, err := s.Spent(p.Since, p.Sessions...)
	if err != nil {
		return 0
	}
	return min(n, desk.MaxAttemptTokens)
}

// tookInAll is took for a piece of work that the agent is through with. It has the answer
// in it that says so.
func (d *deskCLI) tookInAll(config, work string, says int64) int64 {
	if _, had := loadAtWork(config).Work[work]; had && d.counts() && says == 0 {
		_ = d.sleep(context.Background(), writesWithin)
	}
	return d.took(config, work, says)
}

// through forgets a piece of work once the agent has said that it is through with it.
func (d *deskCLI) through(config, work string) {
	w := loadAtWork(config)
	if _, had := w.Work[work]; had {
		delete(w.Work, work)
		w.save(config)
	}
}

// counted says what the desk was told that a piece of work took, unless the agent said so
// itself.
func counted(n, says int64) string {
	if n == 0 || says != 0 {
		return ""
	}
	return fmt.Sprintf(" It took %s tokens, by what this machine keeps of your session.", count(n))
}
