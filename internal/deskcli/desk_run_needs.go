package deskcli

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// With nobody at the keyboard, nobody reads what a run prints either. So what it can't get
// over alone, it asks somebody to look into on the problem's board, which shows that a
// person is needed. It takes that back by itself once it is over.

// trouble is something that a run can't get over alone, by its name in askedFile.
type trouble string

const (
	// forNothing is that one piece of work after the other comes to nothing.
	forNothing trouble = "nothing"
	// cannotWork is that no agent has been able to work here for cannotFor.
	cannotWork trouble = "cannot"
	// hasEnded is that a run ended over something that a person has to change.
	hasEnded trouble = "ended"
)

const (
	// cannotFor is how long no agent may be able to work here before somebody has to look
	// into it. As a rule a plan that is used up can be used again before that.
	cannotFor = 6 * time.Hour
	// isAlone is how long after its start a run takes nobody to be there any more.
	isAlone = time.Hour
	// askAnew is how long whoever answers a question has before it is asked again.
	askAnew = 24 * time.Hour
	// closeTime is how long whoever stops a run may have to wait until it has taken its
	// questions back.
	closeTime = 10 * time.Second
	// askedFile has, in the directory of a run, the questions that it asked and that may
	// still stand on the board. So the next run there can take back what this one left.
	askedFile = "asked.json"
)

// question is one that a run asked on the board, and when it last did.
type question struct {
	ID   string    `json:"id"`
	Text string    `json:"text"`
	At   time.Time `json:"at"`
}

// asked are the questions of the runs in this directory.
func (r *runner) asked() map[trouble]question {
	asked := map[trouble]question{}
	if b, err := os.ReadFile(filepath.Join(r.dir, askedFile)); err == nil {
		_ = json.Unmarshal(b, &asked) // at worst a question stands until somebody closes it
	}
	return asked
}

func (r *runner) keepAsked(asked map[trouble]question) error {
	b, err := json.Marshal(asked)
	if err != nil {
		return err
	}
	return writePrivate(filepath.Join(r.dir, askedFile), b)
}

// needs has somebody look into this: it asks for that on the board, and says here that it
// did, though nobody may be there to read that by now.
func (r *runner) needs(about trouble, text string) {
	if err := r.puts(about, text); err != nil && r.soon.Err() == nil {
		r.says("Can't ask on the problem's board for somebody to look into it: %s", printable(cmpOr(refusal(err), err.Error()), false))
	}
}

// puts puts a question on the board, and after a day once more if nothing got better by
// then. The words are the same then, and to the desk that is the same question unless
// somebody has answered it. Everybody who sees the problem can read it, so it says nothing
// of what an agent said, and nothing that names the machine.
func (r *runner) puts(about trouble, text string) error {
	asked, now := r.asked(), r.d.now()
	if last, again := asked[about]; again {
		if now.Sub(last.At) < askAnew {
			return nil
		}
		text = last.Text
	}
	ctx, cancel := context.WithTimeout(r.soon, callTime)
	defer cancel()
	var s desk.Said
	if err := r.d.callDesk(ctx, r.config, "", desk.ToolSay, desk.SayIn{Problem: r.problem.ID, Text: text, Question: true}, &s); err != nil {
		return err
	}
	if s.New {
		r.says("Asked on the problem's board for somebody to look into it.")
	}
	asked[about] = question{ID: s.ID, Text: text, At: now}
	return r.keepAsked(asked)
}

// over takes back what a run here asked about these. What the desk doesn't answer now stays
// for the next time.
func (r *runner) over(about ...trouble) {
	asked := r.asked()
	was := maps.Clone(asked)
	ctx, cancel := context.WithTimeout(context.Background(), closeTime)
	defer cancel()
	for _, a := range about {
		q, ok := asked[a]
		if !ok {
			continue
		}
		err := r.d.callDesk(ctx, r.config, "", desk.ToolSay, desk.SayIn{Problem: r.problem.ID, Closes: q.ID}, &desk.Said{})
		if err == nil || errors.Is(err, errDeskRefused) { // since it is gone, or not this one's to close
			delete(asked, a)
		}
	}
	if !maps.Equal(was, asked) {
		_ = r.keepAsked(asked) // else it takes the same back again, which does nothing
	}
}

// since is a time as whoever reads the board gets it, wherever they are.
func since(t time.Time) string { return t.UTC().Format("2006-01-02 15:04Z") }
