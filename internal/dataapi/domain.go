package dataapi

import (
	"path"
	"strings"

	"github.com/ns-consult/flyerbase/docs/schemas"
	"github.com/ns-consult/flyerbase/internal/event"
)

// DomainEvents types the create event of a collection's documents by the
// value of one field.
type DomainEvents struct {
	Field string
	Types map[string]string
	// SetApprovalID stamps the document's id as the event's approvalid,
	// so an approval event names itself.
	SetApprovalID bool
}

// ApprovalEvents is the domain mapping for an approvals collection: a new
// approval document with decision "granted" or "denied" is committed as
// approval.v1.granted or approval.v1.denied, carrying its own id as
// approvalid. Who may write one is up to the rules.
var ApprovalEvents = DomainEvents{
	Field:         "decision",
	Types:         map[string]string{"granted": event.ApprovalGranted, "denied": event.ApprovalDenied},
	SetApprovalID: true,
}

func (a *API) domain(ev *event.Event, docPath string, doc map[string]any) {
	coll := strings.SplitN(docPath, "/", 2)[0]
	d, ok := a.Domain[coll]
	if !ok || strings.Count(docPath, "/") != 1 {
		return
	}
	v, _ := doc[d.Field].(string)
	if typ, ok := d.Types[v]; ok {
		ev.Type = typ
		// The data is the document's, but its contract is the domain
		// type's: retype dataschema with it.
		ev.DataSchema = schemas.DataSchema(typ)
		if d.SetApprovalID {
			ev.ApprovalID = path.Base(docPath)
		}
	}
}
