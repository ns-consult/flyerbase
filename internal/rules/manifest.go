package rules

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"

	"github.com/cedar-policy/cedar-go/types"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
)

// manifestFile is the file beside an imported ruleset that says how a request
// to it is shaped (firestore.ManifestFile). The engine only passes it on.
const manifestFile = "paths.json"

// ManifestID names a manifest by its content.
func ManifestID(manifest []byte) string {
	sum := sha256.Sum256(manifest)
	return "m-" + hex.EncodeToString(sum[:])[:12]
}

// ManifestError says that a request was shaped with another manifest than the
// one of the ruleset that decides it. Nothing was evaluated: the names of what
// a rule looked up are numbered in each import, so the ruleset could take one
// answer for another. Want is the manifest to shape the request with.
type ManifestError struct{ Want string }

func (e *ManifestError) Error() string {
	return fmt.Sprintf("rules: the ruleset that decides this request has manifest %s", e.Want)
}

// ErrNoManifest is the error for a manifest that no ruleset in use has.
var ErrNoManifest = errors.New("rules: no ruleset in use has this manifest")

// Manifest is the paths.json of the live or the candidate ruleset that has the
// given id, or of the live one if id is "", with its id.
func (e *Engine) Manifest(_ context.Context, id string) ([]byte, string, error) {
	sets := []*RuleSet{e.current.Load()}
	if c := e.candidate.Load(); c != nil && id != "" {
		sets = append(sets, c.rs)
	}
	for _, rs := range sets {
		if rs.ManifestID != "" && (id == "" || rs.ManifestID == id) {
			return rs.Manifest, rs.ManifestID, nil
		}
	}
	return nil, "", ErrNoManifest
}

var (
	meter = otel.Meter("github.com/ns-consult/flyerbase/rules")
	// manifestMismatches counts what the engine refused to evaluate. A few come
	// with each change of the rules.
	manifestMismatches, _ = meter.Int64Counter("flyerbase.rules.manifest_mismatches",
		metric.WithDescription("Requests not evaluated because they were shaped for another ruleset"))
	shadowSkipped, _ = meter.Int64Counter("flyerbase.rules.shadow_skipped",
		metric.WithDescription("Shadow evaluations left out because the request was shaped for another ruleset, by candidate revision"))
)

// fits reports whether a request shaped with the given manifest can be put to
// rs. One that names none is from a caller that doesn't know of manifests.
func (rs *RuleSet) fits(manifest string) bool {
	return manifest == "" || rs.ManifestID == "" || manifest == rs.ManifestID
}

// knows is the error for a request that names a manifest while rs has none and
// no such entity type: these are the rules from before an import, in a replica
// that is on its way out. Asking again reaches the new ones, so it isn't the
// caller's mistake.
func (rs *RuleSet) knows(ctx context.Context, manifest, resource string) error {
	t := types.EntityType(resource)
	_, entity := rs.Schema.Entities[t]
	_, enum := rs.Schema.Enums[t]
	if manifest == "" || rs.ManifestID != "" || entity || enum {
		return nil
	}
	manifestMismatches.Add(ctx, 1)
	slog.WarnContext(ctx, "a request for imported rules, and the ruleset has no "+manifestFile, "revision", rs.Revision, "manifest", manifest, "type", resource)
	return ErrUnavailable
}

// refuse counts a request that rs can't be asked, and is its error.
func (rs *RuleSet) refuse(ctx context.Context) error {
	manifestMismatches.Add(ctx, 1)
	return &ManifestError{Want: rs.ManifestID}
}

// Is reports whether rs has this revision. The manifest counts into the
// revision of an imported ruleset, and once it didn't: a bundle or a release
// pointer from then still names the revision without it.
func (rs *RuleSet) Is(revision string) bool {
	return revision != "" && (revision == rs.Revision || revision == rs.former)
}
