package auth

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// What a sign-in says beyond the user record: the provider that somebody came
// through, who they are there, and what the provider said of them
// (docs/auth-api.md, "Which provider somebody came through").

// Federation says how an upstream that brokers other providers, such as a Keycloak
// realm, names them in its tokens. Firebase's tokens need only Providers.
type Federation struct {
	// ProviderClaim is the claim with the name of the provider behind a sign-in.
	// Without that claim in a token, the person signed in at the upstream itself.
	ProviderClaim string `json:"providerClaim,omitempty"`
	// SubjectClaim is the claim with their identifier at that provider.
	SubjectClaim string `json:"subjectClaim,omitempty"`
	// Providers are by the name that the upstream gives them. One that isn't here
	// passes on no attributes.
	Providers map[string]FederatedProvider `json:"providers,omitempty"`
}

// FederatedProvider is a provider behind an upstream.
type FederatedProvider struct {
	// Name is what Flyerbase calls it, such as "saml.acme"; without it, as the
	// upstream does.
	Name string `json:"name,omitempty"`
	// Attributes are those passed on, each with the claim that has it. In a Firebase
	// token, that is its name in firebase.sign_in_attributes.
	Attributes map[string]string `json:"attributes,omitempty"`
}

// SignIn is what hooks get to know of a sign-in, and the user's token has.
type SignIn struct {
	// Provider is as in a token's sign_in_provider.
	Provider string `json:"provider"`
	// Subject is the user's identifier at the provider. It is missing for a sign-in
	// without another provider, and if the upstream doesn't tell it.
	Subject string `json:"sub,omitempty"`
	// Attributes are the ones that the config chose.
	Attributes map[string]json.RawMessage `json:"attributes,omitempty"`

	// leftOut says that the attributes were too long for a token.
	leftOut bool
	// session are the claims that beforeUserSignedIn gave this sign-in.
	session map[string]any
}

// The longest identifier and the most attributes, as JSON, that go into a token, in
// bytes. Hooks get all.
const (
	maxSubjectInToken    = 256
	maxAttributesInToken = 2048
)

func (f *Federation) check(firebase bool) error {
	names := map[string]bool{}
	for id, p := range f.Providers {
		name := cmp.Or(p.Name, id)
		if names[name] {
			return fmt.Errorf("federation: two providers are called %q", name)
		}
		names[name] = true
		if slices.Contains([]string{"", providerAnonymous, providerPassword, providerPhone, providerCustom}, name) {
			return fmt.Errorf("federation: a provider can't be called %q", name)
		}
		for as, claim := range p.Attributes {
			if as == "" || claim == "" {
				return fmt.Errorf("federation: provider %q has an attribute without a name or a claim", id)
			}
		}
	}
	if firebase == (f.ProviderClaim != "") || firebase && f.SubjectClaim != "" {
		return errors.New("federation: needs providerClaim, but for Firebase's tokens, which take neither that nor subjectClaim")
	}
	return nil
}

// signIn is what a token of this upstream says of the sign-in.
func (u *Upstream) signIn(c *UpstreamClaims) SignIn {
	fed := u.Federation
	if fed == nil {
		fed = &Federation{}
	}
	in := SignIn{Provider: u.provider(c)}
	from := c.all
	var id string
	switch {
	case c.Firebase != nil:
		id, from = c.Firebase.SignInProvider, c.Firebase.SignInAttributes
		var at []string
		if json.Unmarshal(c.Firebase.Identities[id], &at) == nil && len(at) > 0 && !ownProvider(id) {
			in.Subject = at[0]
		}
	case fed.ProviderClaim != "" && text(c.all[fed.ProviderClaim]) != "":
		id = text(c.all[fed.ProviderClaim])
		in.Provider, in.Subject = id, text(c.all[fed.SubjectClaim])
	default:
		in.Subject = c.Subject
		return in
	}
	p := fed.Providers[id]
	in.Provider = cmp.Or(p.Name, in.Provider)
	for as, claim := range p.Attributes {
		v, ok := from[claim]
		if !ok || string(v) == "null" {
			continue
		}
		if in.Attributes == nil {
			in.Attributes = map[string]json.RawMessage{}
		}
		in.Attributes[as] = v
	}
	return in
}

// ownProvider reports a way to sign in that has no other provider behind it.
func ownProvider(name string) bool {
	return slices.Contains([]string{providerAnonymous, providerPassword, providerPhone, providerCustom}, name)
}

// text is a claim that is a string or a number, or "".
func text(v json.RawMessage) string {
	var s string
	if json.Unmarshal(v, &s) == nil {
		return s
	}
	var n json.Number
	if json.Unmarshal(v, &n) == nil {
		return n.String()
	}
	return ""
}

// forToken leaves out what is too long for a token.
func (in SignIn) forToken() SignIn {
	if len(in.Subject) > maxSubjectInToken {
		in.Subject = ""
	}
	if b, err := json.Marshal(in.Attributes); err != nil || len(b) > maxAttributesInToken {
		in.Attributes, in.leftOut = nil, true
	}
	return in
}

// SignedIn is the data of auth.v1.userSignedIn. It has no attributes.
type SignedIn struct {
	UID      string    `json:"uid"`
	Provider string    `json:"provider"`
	Subject  string    `json:"sub,omitempty"`
	At       time.Time `json:"at"`
}

// keptSignIns is how many of a user's sign-ins stay in the stream.
const keptSignIns = 20

// recordSignIn writes down that u signed in.
func (d *Directory) recordSignIn(ctx context.Context, uid string, in SignIn, at time.Time, by event.Origin) error {
	subj := subject.AuthSignIns(d.Project, d.Env, uid)
	ev, err := d.event(event.UserSignedIn, uid, by, SignedIn{UID: uid, Provider: in.Provider, Subject: in.Subject, At: at.UTC()})
	if err != nil {
		return err
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	if _, err := d.JS.Publish(ctx, subj, b, jetstream.WithMsgID(ev.ID)); err != nil {
		return err
	}
	st, err := d.JS.Stream(ctx, d.Stream())
	if err == nil {
		err = st.Purge(ctx, jetstream.WithPurgeSubject(subj), jetstream.WithPurgeKeep(keptSignIns))
	}
	if err != nil { // the next one does it
		slog.WarnContext(ctx, "auth: a user's oldest sign-ins stay", "err", err)
	}
	return nil
}
