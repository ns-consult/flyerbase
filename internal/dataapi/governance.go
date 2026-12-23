package dataapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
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
	// Personal says whose personal data the collection holds, for erasure
	// (ADR-0014, section 2). Collections without it are reported as
	// unmapped when a user's data is erased.
	Personal *Personal `json:"personal,omitempty"`
}

// Personal maps a collection's documents to the person they are about.
type Personal struct {
	// Subject is "id" (the document id is the uid: users/{uid} and
	// everything under it), "field:<name>" (a top-level or dotted field
	// holds the uid) or "none" (checked: holds no personal data).
	Subject string `json:"subject"`
	// Objects is a storage object key pattern for each matching document,
	// with {id} (the document id) and {uid}, such as "uploads/flyers/{id}".
	Objects string `json:"objects,omitempty"`
}

// SubjectField returns the field path of a "field:<name>" subject.
func (p Personal) SubjectField() ([]string, bool) {
	f, ok := strings.CutPrefix(p.Subject, "field:")
	if !ok {
		return nil, false
	}
	return strings.Split(f, "."), true
}

var fieldSegment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (p Personal) validate() error {
	switch {
	case p.Subject == "id" || p.Subject == "none":
	case strings.HasPrefix(p.Subject, "field:"):
		f, _ := p.SubjectField()
		for _, seg := range f {
			if !fieldSegment.MatchString(seg) {
				return fmt.Errorf("subject %q: field segments must be identifiers", p.Subject)
			}
		}
	default:
		return fmt.Errorf("subject %q must be id, field:<name> or none", p.Subject)
	}
	if p.Objects != "" {
		if p.Subject == "none" {
			return errors.New("objects with subject none")
		}
		if !strings.Contains(p.Objects, "{id}") && !strings.Contains(p.Objects, "{uid}") {
			return fmt.Errorf("objects %q must contain {id} or {uid}", p.Objects)
		}
	}
	return nil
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
		if g.Personal != nil {
			if err := g.Personal.validate(); err != nil {
				return nil, fmt.Errorf("%w: governance %s: personal: %w", ErrBadInput, c, err)
			}
			if strings.Contains(c, "/") {
				return nil, fmt.Errorf("%w: governance %s: personal is set on top-level collections", ErrBadInput, c)
			}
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
