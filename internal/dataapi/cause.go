package dataapi

import (
	"context"
	"fmt"
	"net/http"
	"strconv"

	"github.com/ns-consult/flyerbase/internal/event"
)

// Cause says which event a write is a reaction to. Functions and agents
// pass it so the event the write produces joins the causal chain: same
// correlation id, the triggering event as its cause, one more hop, and the
// trigger's taint. Without it a write starts a new chain.
//
// Over HTTP it is sent as the CloudEvents-style headers Ce-Correlationid,
// Ce-Causationid, Ce-Hops, Ce-Taint and Ce-Approvalid, so a function can
// copy them from the binary-mode event it was invoked with.
type Cause struct {
	CorrelationID string
	CausationID   string
	// Hops of the triggering event. The write gets Hops+1.
	Hops  int
	Taint string
	// ApprovalID is a human approval the write is done under. Rules see it
	// as context.approval, an Approval entity they can inspect; it is
	// recorded on the event.
	ApprovalID string
}

// HeaderCorrelation and friends carry a Cause over HTTP.
const (
	HeaderCorrelation = "Ce-Correlationid"
	HeaderCausation   = "Ce-Causationid"
	HeaderHops        = "Ce-Hops"
	HeaderTaint       = "Ce-Taint"
	HeaderApproval    = "Ce-Approvalid"
)

type causeKey struct{}

// WithCause returns a context whose writes are caused by c.
func WithCause(ctx context.Context, c Cause) context.Context {
	return context.WithValue(ctx, causeKey{}, c)
}

// CauseFrom returns the cause set by WithCause.
func CauseFrom(ctx context.Context) (Cause, bool) {
	c, ok := ctx.Value(causeKey{}).(Cause)
	return c, ok
}

// CauseOf is the cause for writes made in reaction to e.
func CauseOf(e *event.Event) Cause {
	return Cause{CorrelationID: e.CorrelationID, CausationID: e.ID, Hops: e.Hops, Taint: e.Taint, ApprovalID: e.ApprovalID}
}

// SetHeaders writes c onto an outgoing request.
func (c Cause) SetHeaders(h http.Header) {
	set := func(k, v string) {
		if v != "" {
			h.Set(k, v)
		}
	}
	set(HeaderCorrelation, c.CorrelationID)
	set(HeaderCausation, c.CausationID)
	if c.CausationID != "" {
		h.Set(HeaderHops, strconv.Itoa(c.Hops))
	}
	set(HeaderTaint, c.Taint)
	set(HeaderApproval, c.ApprovalID)
}

func causeFromHeaders(h http.Header) (Cause, bool, error) {
	c := Cause{
		CorrelationID: h.Get(HeaderCorrelation), CausationID: h.Get(HeaderCausation),
		Taint: h.Get(HeaderTaint), ApprovalID: h.Get(HeaderApproval),
	}
	if s := h.Get(HeaderHops); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return c, false, fmt.Errorf("%w: bad %s %q", ErrBadInput, HeaderHops, s)
		}
		c.Hops = n
	}
	if (c.CorrelationID == "") != (c.CausationID == "") {
		return c, false, fmt.Errorf("%w: %s and %s go together", ErrBadInput, HeaderCorrelation, HeaderCausation)
	}
	return c, c.CausationID != "" || c.ApprovalID != "" || c.Taint != "", nil
}

// applyCause links ev into its causal chain. An agent's token carries how
// deep its delegation chain is; the event is never shallower than that, so
// a caller cannot reset the hop count by leaving the headers off.
func applyCause(ctx context.Context, p Principal, ev *event.Event) error {
	c, ok := CauseFrom(ctx)
	if ok {
		if c.CausationID != "" {
			ev.CorrelationID, ev.CausationID, ev.Hops = c.CorrelationID, c.CausationID, c.Hops+1
		}
		ev.Taint, ev.ApprovalID = c.Taint, c.ApprovalID
	}
	if p.AuthType == event.AuthAgent && p.Hops > ev.Hops {
		ev.Hops = p.Hops
		if ev.CausationID == "" {
			// A delegated chain with no named cause still needs one for
			// the envelope to be valid; the correlation root stands in.
			ev.CausationID = ev.CorrelationID
		}
	}
	if ev.Hops > event.MaxHops {
		return fmt.Errorf("%w: %d hops, limit %d", event.ErrTooDeep, ev.Hops, event.MaxHops)
	}
	return nil
}
