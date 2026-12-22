package dataapi

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ns-consult/flyerbase/internal/event"
)

// Governance is what a data product contract (docs/contracts.md) says
// about its collection's events: how sensitive they are and what they may
// be used for. The Data API stamps it on every document event of the
// collection, so delivery and agents' policies can act on it.
type Governance struct {
	Sensitivity event.Sensitivity `json:"sensitivity,omitempty"`
	Purpose     []string          `json:"purpose,omitempty"`
}

// ParseGovernance reads collection -> Governance as JSON, the form
// `flyerbase contract render` writes as data.governance.
func ParseGovernance(b []byte) (map[string]Governance, error) {
	var m map[string]Governance
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%w: governance: %w", ErrBadInput, err)
	}
	for c, g := range m {
		switch g.Sensitivity {
		case "", event.Public, event.Internal, event.Confidential, event.Restricted:
		default:
			return nil, fmt.Errorf("%w: governance %s: unknown sensitivity %q", ErrBadInput, c, g.Sensitivity)
		}
		for _, p := range g.Purpose {
			if p == "" || strings.ContainsAny(p, ", ") {
				return nil, fmt.Errorf("%w: governance %s: purpose %q must be one word", ErrBadInput, c, p)
			}
		}
	}
	return m, nil
}

// govern stamps the collection's governance on a document event. A
// sensitivity only ever rises: an event caused by something more
// sensitive than the product keeps that level.
func (a *API) govern(ev *event.Event, docPath string) {
	g, ok := a.Governance[strings.SplitN(docPath, "/", 2)[0]]
	if !ok {
		return
	}
	if g.Sensitivity != "" && sensitivityRank(g.Sensitivity) > sensitivityRank(ev.Sensitivity) {
		ev.Sensitivity = g.Sensitivity
	}
	if len(g.Purpose) > 0 {
		ev.Purpose = strings.Join(g.Purpose, ",")
	}
}

func sensitivityRank(s event.Sensitivity) int {
	switch s {
	case event.Public:
		return 1
	case event.Internal:
		return 2
	case event.Confidential:
		return 3
	case event.Restricted:
		return 4
	}
	return 0
}
