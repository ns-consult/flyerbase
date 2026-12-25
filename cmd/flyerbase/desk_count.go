package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/claudecode"
	"github.com/ns-consult/flyerbase/internal/desk"
)

// An agent can seldom tell what a piece of work took it, and a budget is only as good as
// the counts that go against it. So these commands count for it where they can: Claude Code
// keeps what a session took on this machine. Only the number goes to the desk, and nothing
// fails for a count that can't be had.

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

// session is the one that the agent runs this command in, if its tokens can be counted.
// Its person can switch that off.
func (d *deskCLI) session() (claudecode.Session, bool) {
	if d.getenv("FLYERBASE_DESK_COUNT") == "off" {
		return claudecode.Session{}, false
	}
	return claudecode.Current(d.getenv)
}

// got notes that the agent has a piece of work from now on, and when its lease on that
// began, if there is one. If it goes on with the same, as after a restart, nothing starts
// anew.
func (d *deskCLI) got(config, work string, lease time.Time) {
	s, ok := d.session()
	if !ok {
		return
	}
	w := loadAtWork(config)
	p, had := w.Work[work]
	if !had || !p.Lease.Equal(lease) || lease.IsZero() && d.now().Sub(p.Since) > sameWork {
		p = piece{Since: d.now(), Lease: lease}
	}
	if !slices.Contains(p.Sessions, s.ID) {
		p.Sessions = append(p.Sessions, s.ID)
	}
	w.Work[work] = p
	w.save(config)
}

// gotWork notes whichever kind of work the desk gave.
func (d *deskCLI) gotWork(config string, o desk.WorkOut) {
	switch {
	case o.Judge != nil:
		d.got(config, onObjection(o.Judge.Objection.Spec), time.Time{})
	case o.Attack != nil:
		d.got(config, onAttack(o.Attack.Review.Spec), time.Time{})
	case o.Split != nil:
		d.got(config, onSplit(o.Split.Item.Split), time.Time{})
	case o.Read != nil:
		d.got(config, onChange(o.Read.Change.Handin), time.Time{})
	case o.Change != nil:
		d.got(config, onTask(o.Change.Lease.Task), o.Change.Lease.ClaimedAt)
	case o.Tests != nil:
		d.got(config, onTask(o.Tests.Lease.Task), o.Tests.Lease.ClaimedAt)
	}
}

// took is how many tokens a piece of work has taken the agent so far: what it says, or else
// what its sessions took since it got that. It is 0 if nobody can tell.
func (d *deskCLI) took(config, work string, says int64) int64 {
	s, ok := d.session()
	if says != 0 || !ok {
		return says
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
	_, ok := d.session()
	if _, had := loadAtWork(config).Work[work]; had && ok && says == 0 {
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
