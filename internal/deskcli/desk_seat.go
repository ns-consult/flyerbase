package deskcli

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

const (
	// callTime is how long one call of a desk tool may take.
	callTime = 2 * time.Minute
	// askAgain is how often a -wait asks without a word from the live feed,
	// for what the feed doesn't say, such as a raised budget, and so that the
	// board goes on saying that the agent waits (desk.QuietWait). blindly is
	// how often when it can't follow the feed.
	askAgain, blindly = 5 * time.Minute, time.Minute
	// beatSoonest and beatLatest bound the time between two heartbeats of
	// heartbeat -keep, which is a fifth of what is left of the lease.
	beatSoonest, beatLatest = 10 * time.Second, time.Minute
)

// errTokenRefused is returned when the desk refuses the agent's token, a
// fresh one too.
var errTokenRefused = errors.New("the desk refused the agent's token")

// awaited is something that an agent asks the desk for, and may wait for.
type awaited struct {
	what    string // "a task"
	tool    string
	in      func(until time.Time) any // what the tool takes of one that waits until then
	problem string
	mayBe   func(task string, t desk.FeedTask) bool // whether a task on the live feed may have one
	noneYet []error                                 // the refusals that only mean there is none for now
}

// nextTask asks the desk for a task, or for the one that in names, and waits up
// to wait for it.
func (d *deskCLI) nextTask(path, guest string, in desk.NextIn, wait time.Duration) (desk.NextOut, error) {
	what := "a task"
	if in.Task != "" {
		what = "task " + printable(in.Task, false)
	}
	return await[desk.NextOut](d, path, guest, wait, awaited{what: what, tool: desk.ToolNext, problem: in.Problem,
		in: func(until time.Time) any { in.Until = until; return in },
		mayBe: func(task string, t desk.FeedTask) bool {
			return t.State == desk.StateOpen && (in.Task == "" || in.Task == task)
		},
		// None is ready, or the caller's other agents hold as many as they may.
		noneYet: []error{desk.ErrNoTask, desk.ErrAtLimit}})
}

// nextReview asks the desk for a spec to attack, and waits up to wait for one.
func (d *deskCLI) nextReview(path string, in desk.ReviewIn, wait time.Duration) (desk.ReviewOut, error) {
	return await[desk.ReviewOut](d, path, "", wait, awaited{what: "a spec to attack", tool: desk.ToolReviewNext, problem: in.Problem,
		in: func(until time.Time) any { in.Until = until; return in },
		// A task may get a new spec wherever it stands.
		mayBe:   func(string, desk.FeedTask) bool { return true },
		noneYet: []error{desk.ErrNoReview}})
}

// await asks the desk for something. While there is none, it stays for up to
// wait, and asks again each time the problem's live feed has a task move and
// one may have it, or a note that is new, and now and then besides. The agent
// spends no tokens meanwhile, and has it seconds after it is there. The board
// says that it waits, and until when. What somebody says to the agent ends the
// wait: an agent sees what a command prints once that has ended.
func await[T any](d *deskCLI, path, guest string, wait time.Duration, a awaited) (T, error) {
	var until time.Time
	if wait > 0 {
		until = d.now().Add(wait)
	}
	// A call ends in its own time, not with a wait or a Ctrl-C: the desk may
	// have given a lease by then, and nobody would know.
	look := func() (out T, err error) {
		ctx, cancel := context.WithTimeout(context.Background(), callTime)
		defer cancel()
		err = d.callDesk(ctx, path, guest, a.tool, a.in(until), &out)
		if !until.IsZero() && strings.Contains(refusal(err), `additional properties ["until"]`) {
			until = time.Time{} // an older desk, which doesn't say who waits
			err = d.callDesk(ctx, path, guest, a.tool, a.in(until), &out)
		}
		return out, err
	}
	// What somebody says to the agent can be what brings it work, such as the
	// answer that an item waited for. The desk looks for work first, and for what
	// was said after that, so it can miss work that such an answer has just
	// brought. Then it is asked once more.
	ask := func() (T, error) {
		heard := len(d.heard)
		out, err := look()
		if len(d.heard) > heard && saysOneOf(err, a.noneYet) {
			if again, now := look(); !unanswered(now) {
				return again, now
			}
		}
		return out, err
	}
	out, err := ask()
	if wait <= 0 || !saysOneOf(err, a.noneYet) {
		return out, err
	}
	if len(d.heard) > 0 {
		return out, d.waitEnds(err)
	}
	ctx, stop := d.interrupted()
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	if d.waits != nil {
		d.waits(err)
	} else {
		_, _ = fmt.Fprintf(d.stderr, "Waiting for %s until %s: %s.\n", a.what, localTime(d.now().Add(wait)), refusal(err))
	}
	moved := d.moves(ctx, path, guest, a.problem, a.mayBe)
	for {
		if d.restUntil(ctx, &moved, err) {
			return out, err
		}
		if out, err = ask(); err == nil || !saysOneOf(err, a.noneYet) && !unanswered(err) {
			return out, err
		}
		if len(d.heard) > 0 {
			return out, d.waitEnds(err)
		}
	}
}

// waitEnds says that a wait is over because of what somebody said to the agent,
// and gives back why the desk had nothing else for it.
func (d *deskCLI) waitEnds(err error) error {
	_, _ = fmt.Fprintln(d.stderr, "That ends the wait. Once you have dealt with it, run the same command again to go on waiting.")
	return err
}

// restUntil rests until it is time to ask the desk again: as soon as moved says
// so, and besides after a while, which is shorter when the last call got no
// answer, or when there is no feed to follow. moved is nil from then on. It
// says whether ctx has ended.
func (d *deskCLI) restUntil(ctx context.Context, moved *<-chan struct{}, last error) (over bool) {
	for {
		rest := askAgain
		if *moved == nil || unanswered(last) {
			rest = blindly
		}
		blind := d.restOr(ctx, rest, *moved)
		if ctx.Err() != nil {
			return true
		}
		if !blind {
			return false
		}
		*moved = nil
	}
}

// restOr returns after a while, or as soon as a task has moved or ctx ends.
// It says whether moved was closed, so that there is nothing to follow.
func (d *deskCLI) restOr(ctx context.Context, rest time.Duration, moved <-chan struct{}) (closed bool) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	rested := make(chan struct{})
	go func() {
		defer close(rested)
		_ = d.sleep(ctx, rest)
	}()
	select {
	case _, open := <-moved:
		return !open
	case <-rested: // or ctx ended
		return false
	}
}

// moves says each time a task of a problem has moved, or the feed is first
// read, while mayBe holds for one of them, and each time somebody has written a
// note. Its channel closes when the desk has no live feed to follow.
func (d *deskCLI) moves(ctx context.Context, path, guest, problem string, mayBe func(task string, t desk.FeedTask) bool) <-chan struct{} {
	moved := make(chan struct{}, 1)
	go func() {
		defer close(moved)
		client, err := d.liveClient(path, guest)
		if err != nil {
			return
		}
		l := client.Collection("feeds").Doc(problem).Listen(ctx)
		defer l.Close()
		var (
			stood map[string]desk.FeedTask
			notes desk.FeedNotes
		)
		for {
			v, err := l.Next(ctx)
			if err != nil {
				return
			}
			var f desk.Feed
			if len(v.Docs) == 0 || v.Docs[0].DataTo(&f) != nil {
				continue
			}
			// Not when only the checker moved on, or an agent read a note.
			said := f.Notes != nil && f.Notes.Newest != notes.Newest
			may := false
			if !reflect.DeepEqual(f.Tasks, stood) {
				for task, t := range f.Tasks {
					may = may || mayBe(task, t)
				}
			}
			if stood = f.Tasks; said {
				notes = *f.Notes
			}
			if said || may {
				select {
				case moved <- struct{}{}:
				default: // it hasn't asked since the last one
				}
			}
		}
	}()
	return moved
}

// keep sends heartbeats for the caller's lease on a task until they no longer
// hold it, or the program is stopped: an agent runs it in the background, so
// that a step longer than the lease doesn't cost it the task.
func (d *deskCLI) keep(path, guest string, in desk.HeartbeatIn) error {
	ctx, stop := d.interrupted()
	defer stop()
	kept, err := d.keeps(ctx, path, guest, in, desk.Lease{}, func(l desk.Lease) error {
		_, err := fmt.Fprintf(d.stdout, "Keeping your lease on task %s until you hand it in or give it back, or until %s, when it ends whatever happens.\n",
			printable(l.Task, false), localTime(l.HoldEndsAt))
		return err
	})
	switch now := d.now(); {
	case err == nil:
		return nil // stopped by the agent or its person
	case errors.Is(err, errDeskRefused) && now.Before(kept.ExpiresAt):
		_, err := fmt.Fprintf(d.stdout, "You no longer hold task %s, so there is no lease to keep.\n", printable(in.Task, false))
		return err
	case kept.Task != "" && unanswered(err):
		return fmt.Errorf("the lease on task %s lapsed, because the desk didn't answer: %w", printable(in.Task, false), err)
	}
	return err
}

// keeps sends one heartbeat after another until ctx ends, and then returns no
// error. Once there is no lease to keep, it returns the last one and why: what
// the desk said, or that the desk hasn't answered until the lease lapsed. kept
// is the lease if the caller has it from the desk already. If not, holds is
// called with it when the desk first says that there is one.
func (d *deskCLI) keeps(ctx context.Context, path, guest string, in desk.HeartbeatIn, kept desk.Lease, holds func(desk.Lease) error) (_ desk.Lease, err error) {
	says := in.Tokens
	for {
		in.Tokens = d.took(path, onTask(in.Task), says)
		l, err := d.beat(ctx, path, guest, in)
		switch {
		case ctx.Err() != nil:
			return kept, nil
		case err == nil:
			if kept.Task == "" {
				if err := holds(l); err != nil {
					return kept, err
				}
			}
			kept = l
			in.Note = "" // the agent may have said something newer since
		case kept.Task == "" || !unanswered(err) || !d.now().Before(kept.ExpiresAt):
			return kept, err
		}
		if d.sleep(ctx, min(max(kept.ExpiresAt.Sub(d.now())/5, beatSoonest), beatLatest)) != nil {
			return kept, nil
		}
	}
}

// beat sends one heartbeat of a program that keeps a lease in the background.
func (d *deskCLI) beat(ctx context.Context, path, guest string, in desk.HeartbeatIn) (desk.Lease, error) {
	ctx, cancel := context.WithTimeout(ctx, callTime)
	defer cancel()
	var l desk.Lease
	err := d.look(ctx, path, guest, desk.ToolHeartbeat, in, &l)
	return l, err
}

// refusal is what the desk said when it refused, or "".
func refusal(err error) string {
	if !errors.Is(err, errDeskRefused) {
		return ""
	}
	_, said, _ := strings.Cut(err.Error(), errDeskRefused.Error()+": ")
	return said
}

// saysOneOf says whether the desk refused for one of these reasons, which it
// gives in words.
func saysOneOf(err error, reasons []error) bool {
	said := refusal(err)
	return slices.ContainsFunc(reasons, func(r error) bool { return strings.HasPrefix(said, r.Error()) })
}

// unanswered says that a call failed on the way, or while the desk was
// restarting, so it may work a little later. A refusal, a sign-in that has
// ended or a token the desk doesn't take won't change by itself.
func unanswered(err error) bool {
	for _, final := range lasting {
		if errors.Is(err, final) {
			return false
		}
	}
	return err != nil
}
