package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// importedRules is what -firestore-ruleset changes: the manifest that shapes
// requests as in flyerbase-data, and who a caller is. It verifies tokens as
// unsignedTokens does, without a signature. Emulator only.
type importedRules struct {
	manifest *firestore.Manifest
	// owner is the token that the Firestore endpoint sends for "Bearer owner". It
	// is made up on each start, so no claims of a user's can be the app's server.
	owner string
}

// loadImported reads the ruleset of -firestore-ruleset, or returns nil without
// the flag.
func loadImported(dir, rulesDir, types string) (*importedRules, error) {
	switch {
	case dir == "":
		return nil, nil
	case rulesDir != "":
		return nil, errors.New("-firestore-ruleset replaces -rules: set only one of them")
	case types != "":
		return nil, errors.New("-firestore-ruleset replaces -types: leave -types out, the types are in the ruleset's " + firestore.ManifestFile)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		return nil, fmt.Errorf("-firestore-ruleset needs a directory made by flyerbase rules import, with its %s: %w", firestore.ManifestFile, err)
	}
	return &importedRules{manifest: m, owner: "owner-" + rand.Text()}, nil
}

// collections says where get() and exists() find the documents of a type.
func (r *importedRules) collections() map[string]string {
	out := map[string]string{}
	for _, t := range r.manifest.Types {
		if t.Collection != "" {
			out[t.Name] = t.Collection
		}
	}
	return out
}

// Verify gives the caller's claims as authn.FirebaseVerifier does on a real
// environment: request.auth.token is the token's whole payload. A bare payload
// of an agent or a workload is Flyerbase's own and stays as it is; in a JWT,
// kind is a custom claim like any other.
func (r *importedRules) Verify(ctx context.Context, token string) (json.RawMessage, error) {
	if token == r.owner {
		return json.RawMessage(`{"sub":"firebase-admin","kind":"workload"}`), nil
	}
	raw, err := unsignedTokens{}.Verify(ctx, token)
	if err != nil {
		return nil, err
	}
	var live map[string]json.RawMessage // without an expiry that has passed
	if err := json.Unmarshal(raw, &live); err != nil {
		return nil, errors.New("the token's payload is not a JSON object")
	}
	text := func(name string) (s string) {
		_ = json.Unmarshal(live[name], &s)
		return s
	}
	if kind := text("kind"); !strings.Contains(token, ".") && (kind == "agent" || kind == "workload") {
		return raw, nil
	}
	uid := text("sub")
	if uid == "" {
		uid = text("user_id")
	}
	var fb struct {
		Provider string `json:"sign_in_provider"`
	}
	_ = json.Unmarshal(live["firebase"], &fb)
	var anonymous bool
	_ = json.Unmarshal(live["anonymous"], &anonymous)
	out := map[string]any{"sub": uid, "firebase_uid": uid, "anonymous": anonymous || fb.Provider == "anonymous", "token": payload(token)}
	var roles []string
	if json.Unmarshal(live["roles"], &roles) == nil {
		out["roles"] = roles
	}
	for _, name := range []string{"exp", "auth_time"} {
		var n float64
		if v, ok := live[name]; ok && json.Unmarshal(v, &n) == nil {
			out[name] = v
		}
	}
	return json.Marshal(out)
}

// payload is all that a token says that unsignedTokens took, its expiry too, and
// beside it the custom claims that a token of Flyerbase has under claims.
func payload(token string) map[string]json.RawMessage {
	if parts := strings.Split(token, "."); len(parts) == 3 {
		token = parts[1]
	}
	raw, _ := base64.RawURLEncoding.DecodeString(strings.TrimRight(token, "="))
	var all, own map[string]json.RawMessage
	_ = json.Unmarshal(raw, &all)
	_ = json.Unmarshal(all["claims"], &own)
	for k, v := range own {
		if _, ok := all[k]; !ok {
			all[k] = v
		}
	}
	return all
}
