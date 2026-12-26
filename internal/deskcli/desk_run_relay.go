package deskcli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// An agent that a run started has no sign-in, and its commands need no network. They leave
// each call to the desk in a directory that is there for this agent alone, and the run makes
// the call and leaves the answer there. So an agent can work in a sandbox that lets it write
// into its own directory and nowhere else, has no token that it could give away, and gets no
// more from the desk than the run lets through (#812).

const (
	// relayDir is that directory, in the one of a piece of work, and relaySign the file in
	// there that the agent's commands take for its sign-in.
	relayDir  = "desk"
	relaySign = "config.json"
	// callEnd and answerEnd are what comes after a call's id in the names of the files with
	// that and with the answer.
	callEnd   = ".call"
	answerEnd = ".answer"
	// relayLooks is how often the run looks for calls, and an agent's command for the answer.
	relayLooks = 50 * time.Millisecond
	// relayTime is the most that a call may take, and maxCall how large one may be.
	relayTime = 10 * time.Minute
	maxCall   = 16 << 20
	// callsAtOnce is how many calls of an agent the run makes at the same time.
	callsAtOnce = 4
)

// signIn is the file that the commands of an agent take for its sign-in whose work is in
// dir. They keep their notes beside it.
func signIn(dir string) string { return filepath.Join(dir, relayDir, relaySign) }

// relayedCall is a call as an agent's command leaves it.
type relayedCall struct {
	Tool       string          `json:"tool"`
	In         json.RawMessage `json:"in"`
	Unattended bool            `json:"unattended,omitempty"`
	// Until is how long the command waits for the answer.
	Until time.Time `json:"until"`
}

// relayedAnswer is what came of it, as the run leaves that. An agent's flyerbase can be a
// newer one than the run's, so what these two have in them only ever gets more.
type relayedAnswer struct {
	Out  json.RawMessage `json:"out,omitempty"`
	Said []desk.Message  `json:"said,omitempty"`
	// Error is what went wrong, and Lasting which of the lasting errors that is.
	Error   string `json:"error,omitempty"`
	Lasting string `json:"lasting,omitempty"`
}

// lasting are the errors of a call that another one like it would meet again, each by what
// the run and an agent's command call it between them.
var lasting = map[string]error{
	"refused":       errDeskRefused,
	"signed-out":    errDeskSignedOut,
	"auth-refused":  errAuthRefused,
	"token-refused": errTokenRefused,
	"one-piece":     errOnePiece,
}

// relayedError is an error that the run met on behalf of an agent's command. That says it in
// the same words, and takes it for the same one.
type relayedError struct {
	says string
	is   error // one of the lasting ones, or nil
}

func (e *relayedError) Error() string { return e.says }
func (e *relayedError) Unwrap() error { return e.is }

// errRunHasTokens is returned to an agent whose command needs a token.
var errRunHasTokens = errors.New("flyerbase desk run started you and keeps your sign-in, so there is no token here: commands such as flyerbase desk tasks ask the desk without one")

// relayed has the run make a call for the agent that the sign-in in dir is for, and waits
// for the answer.
func relayed(ctx context.Context, dir string, call *toolCall) error {
	ctx, cancel := context.WithTimeout(ctx, relayTime)
	defer cancel()
	until, _ := ctx.Deadline()
	in, err := json.Marshal(call.in)
	if err != nil {
		return err
	}
	b, err := json.Marshal(relayedCall{Tool: call.tool, In: in, Unattended: call.unattended, Until: until})
	if err != nil {
		return err
	}
	var id [16]byte
	_, _ = rand.Read(id[:]) // which never fails
	left := filepath.Join(dir, hex.EncodeToString(id[:]))
	if err := writePrivate(left+callEnd, b); err != nil {
		return fmt.Errorf("leave a call for flyerbase desk run: %w", err)
	}
	again := time.NewTicker(relayLooks)
	defer again.Stop()
	for b, err = nil, fs.ErrNotExist; errors.Is(err, fs.ErrNotExist); b, err = os.ReadFile(left + answerEnd) {
		select {
		case <-ctx.Done():
			_ = os.Remove(left + callEnd) // which is still there if the run is gone
			return fmt.Errorf("flyerbase desk run, which asks the desk for you, didn't answer: %w", ctx.Err())
		case <-again.C:
		}
	}
	var a relayedAnswer
	if err == nil {
		_ = os.Remove(left + answerEnd)
		err = json.Unmarshal(b, &a)
	}
	if err != nil {
		return fmt.Errorf("read the answer of flyerbase desk run: %w", err)
	}
	call.said = a.Said
	if a.Error != "" {
		return &relayedError{says: a.Error, is: lasting[a.Lasting]}
	}
	return json.Unmarshal(a.Out, call.out)
}

// relay makes the calls of one agent's commands.
type relay struct {
	r *runner
	// at is where they leave them. The agent can put links to other places in there, or in
	// the place of that directory itself, and nothing here follows one.
	at    *os.Root
	stop  context.CancelFunc
	calls sync.WaitGroup
}

// relays begins to make the calls that the commands of an agent leave whose work is in dir.
func (r *runner) relays(dir string) (*relay, error) {
	sign := deskConfig{Relayed: true, Desk: r.sign.Desk, Agent: r.sign.Agent, Person: r.sign.Person, Model: r.sign.Model, Scope: r.sign.Scope}
	if err := saveDeskConfig(signIn(dir), &sign); err != nil {
		return nil, err
	}
	at, err := os.OpenRoot(filepath.Join(dir, relayDir))
	if err != nil {
		return nil, err
	}
	ctx, stop := context.WithCancel(context.Background())
	l := &relay{r: r, at: at, stop: stop}
	l.calls.Go(func() { l.looks(ctx) })
	return l, nil
}

// close ends that, with any call that is still being made.
func (l *relay) close() {
	l.stop()
	l.calls.Wait()
	_ = l.at.Close()
}

// callName is what the file of a call is called.
var callName = regexp.MustCompile(`^[0-9a-f]{32}\` + callEnd + `$`)

// looks makes the calls that are left there until ctx ends.
func (l *relay) looks(ctx context.Context) {
	again := time.NewTicker(relayLooks)
	defer again.Stop()
	free := make(chan struct{}, callsAtOnce)
	for {
		select {
		case <-ctx.Done():
			return
		case <-again.C:
		}
		left, _ := fs.ReadDir(l.at.FS(), ".") // or else it is there the next time
		for _, f := range left {
			if !callName.MatchString(f.Name()) || !f.Type().IsRegular() {
				continue
			}
			select {
			case <-ctx.Done():
				return
			case free <- struct{}{}:
			}
			b, took := l.takes(f.Name())
			if !took {
				<-free
				continue
			}
			l.calls.Go(func() {
				defer func() { <-free }()
				l.leaves(f.Name(), l.makes(ctx, b))
			})
		}
	}
}

// takes reads a call and removes it, so that it is made once at most. It says no if it can't
// do that, or if this is no plain file after all. Only looks may do this, one call after the
// other: where two remove the same file at the same time, a Mac can tell both that they did.
func (l *relay) takes(name string) ([]byte, bool) {
	f, err := l.at.OpenFile(name, os.O_RDONLY|noWait, 0)
	if err != nil {
		return nil, false
	}
	var b []byte
	is, err := f.Stat()
	plain := err == nil && is.Mode().IsRegular()
	if plain {
		b, err = io.ReadAll(io.LimitReader(f, maxCall)) // what is cut off there can't be read
	}
	_ = f.Close()
	return b, plain && err == nil && l.at.Remove(name) == nil
}

// makes asks the desk what a call asks for, as the agent that is signed in here.
func (l *relay) makes(ctx context.Context, b []byte) relayedAnswer {
	var c relayedCall
	if json.Unmarshal(b, &c) != nil || c.Tool == "" {
		// What it has instead may be none of the agent's business.
		return relayedAnswer{Error: fmt.Sprintf("flyerbase desk run can't read this call: want at most %d MiB, as flyerbase desk leaves it", maxCall>>20)}
	}
	a, err := relayedAnswer{}, errOnePiece
	if !slices.Contains(takesWork, c.Tool) {
		ctx, cancel := context.WithDeadline(ctx, c.Until)
		defer cancel()
		call := &toolCall{tool: c.Tool, in: c.In, out: &a.Out, unattended: c.Unattended}
		err = l.r.d.call(ctx, l.r.config, "", call)
		a.Said = call.said
	}
	if err != nil {
		a.Error = err.Error()
	}
	for name, is := range lasting { // an error is one of them at most
		if errors.Is(err, is) {
			a.Lasting = name
		}
	}
	return a
}

// leaves puts the answer to a call where the agent's command looks for it, which finds all
// of it or nothing.
func (l *relay) leaves(call string, a relayedAnswer) {
	b, err := json.Marshal(a)
	if err != nil {
		b, _ = json.Marshal(relayedAnswer{Error: err.Error()})
	}
	id := strings.TrimSuffix(call, callEnd)
	f, err := l.at.OpenFile(id+".half", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return // the command says that it had no answer
	}
	_, err = f.Write(b)
	if closed := f.Close(); err == nil && closed == nil {
		_ = l.at.Rename(id+".half", id+answerEnd)
	}
}

// saysThrough says whether the commands of the agent have noted that it is through with a
// piece of work. It says no if their notes are gone: the agent can have cleaned up.
func (l *relay) saysThrough(work string) bool {
	b, err := l.at.ReadFile(atWorkPath(relaySign))
	var notes atWork
	if err != nil || json.Unmarshal(b, &notes) != nil || notes.Work == nil {
		return false
	}
	_, has := notes.Work[work]
	return !has
}
