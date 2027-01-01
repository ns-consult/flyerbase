package rules

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
)

// Resolver is a Loader that also works out the conditions of an imported
// ruleset for files that look up documents (firestore.get() and
// firestore.exists() in a storage.rules file). The enforcement point can't
// read documents, so it sends what those conditions ask about in
// Request.Lookup, and the engine adds the names of the ones that hold to
// context.matches before the policies decide. If the documents can't be
// read, the error is ErrUnavailable and nothing is decided.
type Resolver interface {
	Resolve(ctx context.Context, manifest []byte, lookup json.RawMessage) ([]string, error)
}

// resolve adds to ctxMap["matches"] what the Loader finds for r.Lookup. Without
// a Resolver, no condition that looks something up holds.
func (e *Engine) resolve(ctx context.Context, rs *RuleSet, r Request, ctxMap map[string]any) error {
	if len(r.Lookup) == 0 {
		return nil
	}
	res, ok := e.Loader.(Resolver)
	if !ok || rs.Manifest == nil {
		slog.WarnContext(ctx, "a request asks for documents, and the rules service reads none: start it with -imported, -nats, -project and -env", "revision", rs.Revision)
		return nil
	}
	found, err := res.Resolve(ctx, rs.Manifest, r.Lookup)
	if err != nil {
		return err
	}
	if len(found) == 0 {
		return nil
	}
	var matches []any
	switch m := ctxMap["matches"].(type) {
	case nil:
	case []any:
		matches = append(matches, m...)
	case []string:
		for _, s := range m {
			matches = append(matches, s)
		}
	default:
		return fmt.Errorf("%w: context.matches isn't a list", ErrBadInput)
	}
	for _, s := range found {
		matches = append(matches, s)
	}
	ctxMap["matches"] = matches
	return nil
}
