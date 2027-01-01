package rules

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/rollout"
)

// Both serves the rules of an app's documents and the Storage rules that it
// imported for its files, each with an engine of its own, as if each had a
// service of its own (flyerbase-rules -storage-rules). A request goes to one
// of the two and is decided by it alone: the rules of one never see a request
// for the other, so a match of storage.rules opens no document, and the same
// names in both are no problem.
//
// A request is about files if it names the manifest of Files, or names none
// and Files has an action of its name for its type of resource (the Storage
// API asks about a StorageObject, without a manifest). Every other request is
// about documents: the Data API names the manifest of an imported ruleset in
// each request.
type Both struct {
	Documents *Engine
	Files     *Engine
}

// forFiles says whether a request with this manifest, action and type of
// resource is one for Files.
func (b *Both) forFiles(manifest, action, resourceType string) bool {
	files := b.Files.RuleSet()
	if manifest != "" {
		return manifest == files.ManifestID && manifest != b.Documents.RuleSet().ManifestID
	}
	act, ok := files.Schema.Actions[types.NewEntityUID("Action", types.String(action))]
	return ok && act.AppliesTo != nil && slices.Contains(act.AppliesTo.Resources, types.EntityType(resourceType))
}

func (b *Both) engineFor(r Request) *Engine {
	if b.forFiles(r.Manifest, r.Action, r.Resource.Type) {
		return b.Files
	}
	return b.Documents
}

// Evaluate decides r with the engine that it is for.
func (b *Both) Evaluate(ctx context.Context, r Request) (Decision, error) {
	return b.engineFor(r).Evaluate(ctx, r)
}

// EvaluateAll decides rs in order, as Engine.EvaluateAll does. What the
// requests for documents load isn't used for those for files, nor the other
// way round: the two rulesets read documents each in their own way.
func (b *Both) EvaluateAll(ctx context.Context, rs []Request) ([]Decision, error) {
	ctxs := map[*Engine]context.Context{b.Documents: withBatch(ctx), b.Files: withBatch(ctx)}
	out := make([]Decision, 0, len(rs))
	for _, r := range rs {
		e := b.engineFor(r)
		d, err := e.Evaluate(ctxs[e], r)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

// Shadow asks each question of the engine that its request is for.
func (b *Both) Shadow(ctx context.Context, qs []ShadowQuestion) {
	for _, q := range qs {
		b.engineFor(q.Request).Shadow(ctx, []ShadowQuestion{q})
	}
}

// Plan plans with the engine that r is for.
func (b *Both) Plan(ctx context.Context, r PlanRequest) (Plan, error) {
	if b.forFiles(r.Manifest, r.Action, r.ResourceType) {
		return b.Files.Plan(ctx, r)
	}
	return b.Documents.Plan(ctx, r)
}

// Manifest is that of the rules for documents, which the Data API and the
// realtime gateway shape their requests with. The Storage API reads the one of
// its rules from their directory.
func (b *Both) Manifest(ctx context.Context, id string) ([]byte, string, error) {
	return b.Documents.Manifest(ctx, id)
}

// Revision changes whenever the live ruleset of either engine does, and is
// the same for the same two rulesets wherever they are. A decision names the
// revision of the ruleset that made it.
func (b *Both) Revision() string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "documents\x00%s\x00files\x00%s\x00", b.Documents.Revision(), b.Files.Revision())
	return revision(h)
}

// Candidate is that of the rules for documents. Those for files have none.
func (b *Both) Candidate() (*RuleSet, rollout.Traffic) { return b.Documents.Candidate() }
