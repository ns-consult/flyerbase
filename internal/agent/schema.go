package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/event"
)

// shape is a grant's write schema, compiled once.
type shape struct {
	raw      json.RawMessage
	resolved *jsonschema.Resolved
	set      map[string]string
}

func compileShape(g v1alpha1.ToolGrant) (*shape, error) {
	sh := &shape{raw: json.RawMessage(`{"type":"object"}`), set: g.Set}
	if len(g.Schema) == 0 {
		return sh, nil
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(g.Schema, &s); err != nil {
		return nil, fmt.Errorf("tool %s: schema: %w", g.Platform, err)
	}
	r, err := s.Resolve(nil)
	if err != nil {
		return nil, fmt.Errorf("tool %s: schema: %w", g.Platform, err)
	}
	sh.raw, sh.resolved = g.Schema, r
	return sh, nil
}

// check validates what the model wants to write, then applies the fields
// the grant fixes. The model sees validation errors and can correct itself.
func (sh *shape) check(data map[string]any, s *Session) (map[string]any, error) {
	if sh.resolved != nil {
		// Round-trip so numbers and nesting look as JSON Schema expects.
		var inst any
		b, _ := json.Marshal(data)
		_ = json.Unmarshal(b, &inst)
		if err := sh.resolved.Validate(inst); err != nil {
			return nil, fmt.Errorf("does not match the schema: %w", err)
		}
	}
	for k, v := range sh.set {
		if data == nil {
			data = map[string]any{}
		}
		data[k] = expand(v, s)
	}
	return data, nil
}

func expand(v string, s *Session) string {
	if !strings.Contains(v, "${") {
		return v
	}
	var od event.ObjectData
	_ = json.Unmarshal(s.Trigger.Data, &od)
	return strings.NewReplacer(
		"${initiator}", Initiator(s.Trigger),
		"${trigger.id}", s.Trigger.ID,
		"${trigger.subject}", s.Trigger.Subject,
		"${object.bucket}", od.Bucket,
		"${object.name}", od.Name,
		"${now}", time.Now().UTC().Format(time.RFC3339),
	).Replace(v)
}
