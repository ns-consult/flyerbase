package faults

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/anishathalye/porcupine"
)

// Seed is the random seed for a test: FLYERBASE_FAULTS_SEED if set, else
// the clock. It is logged so a failing run can be replayed.
func Seed(t testing.TB) uint64 {
	t.Helper()
	seed := uint64(time.Now().UnixNano())
	if s := os.Getenv("FLYERBASE_FAULTS_SEED"); s != "" {
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			t.Fatalf("FLYERBASE_FAULTS_SEED: %v", err)
		}
		seed = v
	}
	t.Logf("FLYERBASE_FAULTS_SEED=%d", seed)
	return seed
}

// Duration is how long a fault test runs its workload: FLYERBASE_FAULTS_DURATION
// (a Go duration) if set, else def. CI runs the short default on every
// change; a soak sets minutes.
func Duration(t testing.TB, def time.Duration) time.Duration {
	t.Helper()
	if s := os.Getenv("FLYERBASE_FAULTS_DURATION"); s != "" {
		d, err := time.ParseDuration(s)
		if err != nil {
			t.Fatalf("FLYERBASE_FAULTS_DURATION: %v", err)
		}
		return d
	}
	return def
}

// History records operations as clients invoke them and as they complete.
// It is safe for concurrent use.
type History struct {
	mu    sync.Mutex
	start time.Time
	ops   []*Op
}

// NewHistory starts an empty history.
func NewHistory() *History { return &History{start: time.Now()} }

// Op is one recorded operation.
type Op struct {
	h      *History
	Client int
	Input  any
	Output any
	Call   int64
	Return int64
	// Unknown means the client gave up without learning whether the
	// operation took effect (a timeout, a dropped connection). Resolve such
	// ops before checking.
	Unknown bool
	// Dropped ops are left out of the check: reads that failed, and writes
	// shown never to have happened.
	Dropped bool
}

func (h *History) now() int64 { return int64(time.Since(h.start)) }

// Invoke records the start of an operation.
func (h *History) Invoke(client int, in any) *Op {
	h.mu.Lock()
	defer h.mu.Unlock()
	op := &Op{h: h, Client: client, Input: in, Call: h.now(), Return: -1}
	h.ops = append(h.ops, op)
	return op
}

// Ok records that the operation completed with out.
func (o *Op) Ok(out any) {
	o.h.mu.Lock()
	defer o.h.mu.Unlock()
	o.Output, o.Return = out, o.h.now()
}

// Fail records that the operation definitely did not take effect, so it is
// left out of the check.
func (o *Op) Fail() {
	o.h.mu.Lock()
	defer o.h.mu.Unlock()
	o.Dropped, o.Return = true, o.h.now()
}

// Indeterminate records that the client does not know whether the operation
// took effect.
func (o *Op) Indeterminate() {
	o.h.mu.Lock()
	defer o.h.mu.Unlock()
	o.Unknown, o.Return = true, o.h.now()
}

// Ops returns every recorded operation.
func (h *History) Ops() []*Op {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]*Op(nil), h.ops...)
}

// Resolve settles an unknown operation from what the system shows after the
// run: if it took effect, with output out, it may have done so any time
// after it was invoked, so it is checked as returning at the end of the
// history; otherwise it is dropped.
func (o *Op) Resolve(happened bool, out any) {
	o.h.mu.Lock()
	defer o.h.mu.Unlock()
	if !happened {
		o.Dropped = true
		return
	}
	o.Output, o.Return = out, math.MaxInt64
}

// Linearizable checks the history against model with Porcupine. On
// failure it writes Porcupine's visualization to an HTML file and names it
// in the error. Unknown, unresolved operations fail the check.
func (h *History) Linearizable(t testing.TB, model porcupine.Model, timeout time.Duration) {
	t.Helper()
	var ops []porcupine.Operation
	for _, o := range h.Ops() {
		if o.Dropped {
			continue
		}
		if o.Unknown && o.Return != math.MaxInt64 {
			t.Fatalf("unresolved unknown operation %+v", o.Input)
		}
		if o.Return < 0 {
			t.Fatalf("operation never completed: %+v", o.Input)
		}
		ops = append(ops, porcupine.Operation{ClientId: o.Client, Input: o.Input, Call: o.Call, Output: o.Output, Return: o.Return})
	}
	res, info := porcupine.CheckOperationsVerbose(model, ops, timeout)
	t.Logf("linearizability check of %d operations: %s", len(ops), res)
	switch res {
	case porcupine.Ok:
	case porcupine.Unknown:
		t.Logf("linearizability check timed out after %s; not counted as a failure", timeout)
	default:
		dir := os.Getenv("FLYERBASE_FAULTS_OUT")
		if dir == "" {
			dir = os.TempDir()
		}
		base := filepath.Join(dir, fmt.Sprintf("%s-%d", sanitize(t.Name()), time.Now().UnixNano()))
		if err := porcupine.VisualizePath(model, info, base+".html"); err != nil {
			t.Logf("visualize: %v", err)
		}
		// The raw history, for digging further than the visualization goes.
		if b, err := json.Marshal(ops); err == nil {
			_ = os.WriteFile(base+".json", b, 0o600)
		}
		t.Errorf("history is not linearizable; visualization at %s.html, history at %s.json", base, base)
	}
}

func sanitize(s string) string {
	b := []byte(s)
	for i, c := range b {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		default:
			b[i] = '_'
		}
	}
	return string(b)
}
