package auth

import (
	"cmp"
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The SAML and OIDC providers behind a Keycloak realm, one per customer, declared in a
// file (docs/auth-api.md, "A provider for each customer").

// ProviderConfig is one of them. The fields are named as in Firebase's Admin SDK, so that
// what its listProviderConfigs returns can be used as it is.
type ProviderConfig struct {
	// ID starts with "saml." or "oidc.".
	ID          string `json:"providerId"`
	DisplayName string `json:"displayName,omitempty"`
	Enabled     *bool  `json:"enabled,omitempty"` // true without it

	// For SAML. RPEntityID is what the realm calls itself at the provider, by default
	// its issuer.
	IDPEntityID     string   `json:"idpEntityId,omitempty"`
	SSOURL          string   `json:"ssoURL,omitempty"`
	Certificates    []string `json:"x509Certificates,omitempty"`
	RPEntityID      string   `json:"rpEntityId,omitempty"`
	SignRequests    bool     `json:"enableRequestSigning,omitempty"`
	FirebaseHandler string   `json:"callbackURL,omitempty"` // Firebase's, not used

	// For OIDC. The secret is given here or in a file.
	Issuer           string          `json:"issuer,omitempty"`
	ClientID         string          `json:"clientId,omitempty"`
	ClientSecret     string          `json:"clientSecret,omitempty"`
	ClientSecretFile string          `json:"clientSecretFile,omitempty"`
	ResponseType     json.RawMessage `json:"responseType,omitempty"` // Firebase's, not used

	// TrustEmail takes an address as verified because this provider says so.
	TrustEmail bool `json:"trustEmail,omitempty"`
	// Profile has the provider's names of email, firstName and lastName. An OIDC
	// provider needs none.
	Profile map[string]string `json:"profile,omitempty"`
	// Attributes are kept with the user: the provider's name, and the realm's.
	Attributes map[string]string `json:"attributes,omitempty"`
}

const (
	samlPrefix, oidcPrefix = "saml.", "oidc."
	// ownMapper starts the names of the mappers that belong to the file. Others are
	// left alone.
	ownMapper = "flyerbase "
)

var providerID = regexp.MustCompile(`^(saml|oidc)\.[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

// ReadProviders reads a list of providers. A problem names the provider.
func ReadProviders(r io.Reader) ([]ProviderConfig, error) {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	var out []ProviderConfig
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("providers: %w", err)
	}
	seen := map[string]bool{}
	for i := range out {
		if seen[out[i].ID] {
			return nil, fmt.Errorf("provider %s is there twice", out[i].ID)
		}
		seen[out[i].ID] = true
		if err := out[i].check(); err != nil {
			return nil, fmt.Errorf("provider %q: %w", out[i].ID, err)
		}
	}
	return out, nil
}

func (p *ProviderConfig) saml() bool { return strings.HasPrefix(p.ID, samlPrefix) }

func (p *ProviderConfig) check() error {
	if !providerID.MatchString(p.ID) {
		return errors.New(`providerId is "saml." or "oidc." and letters, digits, dots, dashes or underscores`)
	}
	for name := range p.Profile {
		if !slices.Contains([]string{"email", "firstName", "lastName"}, name) {
			return fmt.Errorf("profile has %q; it takes email, firstName and lastName", name)
		}
	}
	for from, to := range p.Attributes {
		if from == "" || to == "" || slices.Contains([]string{"username", "email", "firstName", "lastName"}, to) {
			return fmt.Errorf("attributes has %q for %q; the user's own fields go into profile", to, from)
		}
	}
	if p.saml() {
		switch {
		case p.Issuer != "" || p.ClientID != "" || p.ClientSecret != "" || p.ClientSecretFile != "":
			return errors.New("a SAML provider has no issuer, clientId or client secret")
		case p.IDPEntityID == "":
			return errors.New("idpEntityId is missing")
		case len(p.Certificates) == 0:
			return errors.New("x509Certificates is missing: without one nobody could tell its answers from forged ones")
		}
		if err := httpsURL(p.SSOURL); err != nil {
			return fmt.Errorf("ssoURL: %w", err)
		}
		for i, c := range p.Certificates {
			raw, _, err := certificate(c)
			if err != nil {
				return fmt.Errorf("x509Certificates, number %d: %w", i+1, err)
			}
			p.Certificates[i] = raw
		}
		return nil
	}
	switch {
	case p.IDPEntityID != "" || p.SSOURL != "" || len(p.Certificates) > 0 || p.RPEntityID != "" || p.SignRequests:
		return errors.New("an OIDC provider has no SAML settings")
	case p.ClientID == "":
		return errors.New("clientId is missing")
	case (p.ClientSecret == "") == (p.ClientSecretFile == ""):
		return errors.New("needs clientSecret or clientSecretFile: the realm uses the code flow, which Firebase's default doesn't")
	}
	if err := httpsURL(p.Issuer); err != nil {
		return fmt.Errorf("issuer: %w", err)
	}
	return nil
}

func httpsURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.Scheme != "https" && (u.Scheme != "http" || u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") {
		return fmt.Errorf("%q isn't an https URL", s)
	}
	return nil
}

// certificate returns a certificate, given as PEM or its base64 alone, as Keycloak
// takes it.
func certificate(s string) (string, *x509.Certificate, error) {
	var b strings.Builder
	for line := range strings.Lines(s) {
		if !strings.HasPrefix(line, "-----") {
			b.WriteString(strings.TrimSpace(line))
		}
	}
	der, err := base64.StdEncoding.DecodeString(b.String())
	if err != nil {
		return "", nil, errors.New("not a certificate in PEM or base64")
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		return "", nil, fmt.Errorf("not a certificate: %w", err)
	}
	return b.String(), c, nil
}

// Provider is one that the realm has.
type Provider struct {
	ID          string `json:"providerId"`
	DisplayName string `json:"displayName,omitempty"`
	Enabled     bool   `json:"enabled"`
	// CallbackURL and RPEntityID are what the customer's administrator enters: the
	// assertion consumer URL or redirect URI, and the service provider's entity ID.
	CallbackURL string `json:"callbackURL"`
	RPEntityID  string `json:"rpEntityId,omitempty"`
	Issuer      string `json:"issuer,omitempty"` // or the SAML entity ID
	// CertificatesUntil is when each of its signing certificates ends.
	CertificatesUntil []time.Time `json:"certificatesUntil,omitempty"`
}

// ProviderChange is what SyncProviders did to one.
type ProviderChange struct {
	ID string `json:"providerId"`
	// Did is "created", "updated", "deleted" or "unchanged".
	Did string `json:"did"`
	// Fields are the settings that changed.
	Fields []string `json:"fields,omitempty"`
}

// kcProvider is an identity provider as the admin API has it. Settings that aren't ours
// stay as somebody made them.
type kcProvider map[string]any

func (p kcProvider) id() string { s, _ := p["alias"].(string); return s }

func (p kcProvider) config() map[string]any {
	c, _ := p["config"].(map[string]any)
	return c
}

func (p kcProvider) setting(name string) string { s, _ := p.config()[name].(string); return s }

const providersPath = "/identity-provider/instances"

func (k *KeycloakAdmin) providers(ctx context.Context) (map[string]kcProvider, error) {
	const page = 50
	out := map[string]kcProvider{}
	for first := 0; ; first += page {
		var ps []kcProvider
		if _, err := k.admin(ctx, http.MethodGet, fmt.Sprintf("%s?briefRepresentation=false&first=%d&max=%d", providersPath, first, page), nil, &ps); err != nil {
			return nil, err
		}
		for _, p := range ps {
			if providerID.MatchString(p.id()) {
				out[p.id()] = p
			}
		}
		if len(ps) < page {
			return out, nil
		}
	}
}

// Providers lists the realm's SAML and OIDC providers, by ID.
func (k *KeycloakAdmin) Providers(ctx context.Context) ([]Provider, error) {
	all, err := k.providers(ctx)
	if err != nil {
		return nil, err
	}
	out := []Provider{}
	for _, id := range slices.Sorted(maps.Keys(all)) {
		p := all[id]
		o := Provider{ID: id, CallbackURL: k.callback(id)}
		o.DisplayName, _ = p["displayName"].(string)
		o.Enabled, _ = p["enabled"].(bool)
		if strings.HasPrefix(id, samlPrefix) {
			o.Issuer = p.setting("idpEntityId")
			o.RPEntityID = cmp.Or(p.setting("entityId"), strings.TrimSuffix(k.Issuer, "/"))
			for c := range strings.SplitSeq(p.setting("signingCertificate"), ",") {
				if _, cert, err := certificate(c); err == nil {
					o.CertificatesUntil = append(o.CertificatesUntil, cert.NotAfter.UTC())
				}
			}
		} else {
			o.Issuer = p.setting("issuer")
		}
		out = append(out, o)
	}
	return out, nil
}

func (k *KeycloakAdmin) callback(id string) string {
	return strings.TrimSuffix(k.Issuer, "/") + "/broker/" + url.PathEscape(id) + "/endpoint"
}

// DeleteProvider deletes a provider, and with it the realm's links of everybody who
// signed in through it.
func (k *KeycloakAdmin) DeleteProvider(ctx context.Context, id string) error {
	if !providerID.MatchString(id) {
		return fmt.Errorf("%q isn't the ID of a SAML or OIDC provider", id)
	}
	_, err := k.admin(ctx, http.MethodDelete, providersPath+"/"+url.PathEscape(id), nil, nil)
	return err
}

// SyncProviders creates and updates providers until the realm has them as declared. With
// prune it deletes the realm's other SAML and OIDC providers. With dry it only says what
// it would do. It returns what it did also with an error, at which it stops: running it
// again goes on.
func (k *KeycloakAdmin) SyncProviders(ctx context.Context, want []ProviderConfig, prune, dry bool) ([]ProviderChange, error) {
	have, err := k.providers(ctx)
	if err != nil {
		return nil, err
	}
	var out []ProviderChange
	declared := map[string]bool{}
	for _, p := range want {
		declared[p.ID] = true
		c, err := k.syncProvider(ctx, p, have[p.ID], dry)
		if err != nil {
			return out, fmt.Errorf("provider %s: %w", p.ID, err)
		}
		out = append(out, c)
	}
	if !prune {
		return out, nil
	}
	for _, id := range slices.Sorted(maps.Keys(have)) {
		if declared[id] {
			continue
		}
		if !dry {
			if err := k.DeleteProvider(ctx, id); err != nil {
				return out, fmt.Errorf("provider %s: %w", id, err)
			}
		}
		out = append(out, ProviderChange{ID: id, Did: "deleted"})
	}
	return out, nil
}

func (k *KeycloakAdmin) syncProvider(ctx context.Context, p ProviderConfig, have kcProvider, dry bool) (ProviderChange, error) {
	config, err := k.settings(ctx, p)
	if err != nil {
		return ProviderChange{}, err
	}
	c := ProviderChange{ID: p.ID, Did: "unchanged"}
	next := kcProvider{"config": map[string]any{}}
	maps.Copy(next, have)
	next["config"] = maps.Clone(next.config())
	fields := map[string]any{
		"alias": p.ID, "providerId": strings.TrimSuffix(p.ID[:len(samlPrefix)], "."), "displayName": p.DisplayName,
		"enabled": p.Enabled == nil || *p.Enabled, "trustEmail": p.TrustEmail,
		// The realm's own sign-in page must not tell one customer of the others.
		"hideOnLogin": true,
	}
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		v := fields[name]
		if was, ok := next[name]; !ok && (v == "" || v == false) || ok && was == v {
			continue
		}
		next[name] = v
		c.Fields = append(c.Fields, name)
	}
	for _, name := range slices.Sorted(maps.Keys(config)) {
		v := config[name]
		was, _ := next.config()[name].(string)
		next.config()[name] = v
		// The realm doesn't tell the secret, so it is written each time.
		if was != v && name != "clientSecret" {
			c.Fields = append(c.Fields, name)
		}
	}
	path := providersPath + "/" + url.PathEscape(p.ID)
	_, secretGiven := config["clientSecret"]
	switch {
	case have == nil:
		c = ProviderChange{ID: p.ID, Did: "created"}
		if !dry {
			// Nobody signs in until the mappers are there too.
			first := maps.Clone(next)
			first["enabled"] = false
			_, err = k.admin(ctx, http.MethodPost, providersPath, first, nil)
		}
	case len(c.Fields) > 0 || secretGiven:
		if !dry {
			_, err = k.admin(ctx, http.MethodPut, path, next, nil)
		}
	}
	if err != nil {
		return c, err
	}
	changed, err := k.syncMappers(ctx, p, path, have == nil, dry)
	if err != nil {
		return c, err
	}
	if have == nil && !dry && next["enabled"] == true {
		if _, err := k.admin(ctx, http.MethodPut, path, next, nil); err != nil {
			return c, err
		}
	}
	if have != nil {
		if c.Fields = append(c.Fields, changed...); len(c.Fields) > 0 {
			c.Did = "updated"
		}
	}
	return c, nil
}

// settings are the provider's settings in Keycloak's words.
func (k *KeycloakAdmin) settings(ctx context.Context, p ProviderConfig) (map[string]string, error) {
	if p.saml() {
		return map[string]string{
			"idpEntityId": p.IDPEntityID, "singleSignOnServiceUrl": p.SSOURL, "entityId": cmp.Or(p.RPEntityID, strings.TrimSuffix(k.Issuer, "/")),
			"validateSignature": "true", "signingCertificate": strings.Join(p.Certificates, ","),
			"wantAuthnRequestsSigned": fmt.Sprint(p.SignRequests), "signatureAlgorithm": "RSA_SHA256",
			"postBindingAuthnRequest": "true", "postBindingResponse": "true",
			// The person is whom the NameID names, in the format that the provider likes.
			"nameIDPolicyFormat": "urn:oasis:names:tc:SAML:1.1:nameid-format:unspecified", "principalType": "SUBJECT",
			"syncMode": "FORCE",
		}, nil
	}
	secret := p.ClientSecret
	if p.ClientSecretFile != "" {
		b, err := os.ReadFile(p.ClientSecretFile)
		if err != nil {
			return nil, err
		}
		if secret = strings.TrimSpace(string(b)); secret == "" {
			return nil, fmt.Errorf("%s is empty", p.ClientSecretFile)
		}
	}
	d, err := k.discover(ctx, p.Issuer)
	if err != nil {
		return nil, err
	}
	method := "client_secret_basic" // what a provider that says nothing takes
	if slices.Contains(d.AuthMethods, "client_secret_post") {
		method = "client_secret_post"
	}
	return map[string]string{
		"issuer": d.Issuer, "authorizationUrl": d.Authorization, "tokenUrl": d.Token, "jwksUrl": d.JWKS,
		"useJwksUrl": "true", "validateSignature": "true", "clientId": p.ClientID, "clientSecret": secret, "clientAuthMethod": method,
		"defaultScope": "openid email profile", "syncMode": "FORCE",
	}, nil
}

type discovery struct {
	Issuer        string   `json:"issuer"`
	Authorization string   `json:"authorization_endpoint"`
	Token         string   `json:"token_endpoint"`
	JWKS          string   `json:"jwks_uri"`
	AuthMethods   []string `json:"token_endpoint_auth_methods_supported"`
}

func (k *KeycloakAdmin) discover(ctx context.Context, issuer string) (discovery, error) {
	var d discovery
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(issuer, "/")+"/.well-known/openid-configuration", nil)
	if err != nil {
		return d, err
	}
	res, err := k.client().Do(req)
	if err != nil {
		return d, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return d, fmt.Errorf("%s: %s", req.URL, res.Status)
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&d); err != nil {
		return d, fmt.Errorf("%s: %w", req.URL, err)
	}
	if strings.TrimSuffix(d.Issuer, "/") != strings.TrimSuffix(issuer, "/") {
		return d, fmt.Errorf("%s names another issuer, %q", req.URL, d.Issuer)
	}
	for _, u := range []string{d.Authorization, d.Token, d.JWKS} {
		if err := httpsURL(u); err != nil {
			return d, fmt.Errorf("%s: %w", req.URL, err)
		}
	}
	return d, nil
}

type kcMapper struct {
	ID       string            `json:"id,omitempty"`
	Name     string            `json:"name"`
	Provider string            `json:"identityProviderAlias"`
	Mapper   string            `json:"identityProviderMapper"`
	Config   map[string]string `json:"config"`
}

// syncMappers keeps what goes from the provider's answer to the user.
func (k *KeycloakAdmin) syncMappers(ctx context.Context, p ProviderConfig, path string, created, dry bool) ([]string, error) {
	kind, claim := "oidc-user-attribute-idp-mapper", "claim"
	if p.saml() {
		kind, claim = "saml-user-attribute-idp-mapper", "attribute.name"
	}
	want := map[string]kcMapper{}
	add := func(name, mapper string, config map[string]string) {
		config["syncMode"] = "INHERIT" // each sign-in brings the value of the day
		want[ownMapper+name] = kcMapper{Name: ownMapper + name, Provider: p.ID, Mapper: mapper, Config: config}
	}
	for to, from := range p.Profile {
		add(to, kind, map[string]string{claim: from, "user.attribute": to})
	}
	for from, to := range p.Attributes {
		add("attribute "+to, kind, map[string]string{claim: from, "user.attribute": to})
	}
	if !p.saml() { // for the token's sign_in_sub; a SAML user's name is the NameID
		add("subject", "oidc-username-idp-mapper", map[string]string{"template": "${CLAIM.sub}", "target": "BROKER_USERNAME"})
	}
	var have []kcMapper
	if !created {
		if _, err := k.admin(ctx, http.MethodGet, path+"/mappers", nil, &have); err != nil {
			return nil, err
		}
	}
	var changed []string
	do := func(name, method, path string, body any) error {
		changed = append(changed, strings.TrimPrefix(name, ownMapper))
		if dry {
			return nil
		}
		_, err := k.admin(ctx, method, path, body, nil)
		return err
	}
	for _, m := range have {
		if !strings.HasPrefix(m.Name, ownMapper) {
			continue
		}
		w, ok := want[m.Name]
		delete(want, m.Name)
		var err error
		switch {
		case !ok:
			err = do(m.Name, http.MethodDelete, path+"/mappers/"+url.PathEscape(m.ID), nil)
		case w.Mapper != m.Mapper || !maps.Equal(w.Config, m.Config):
			w.ID = m.ID
			err = do(m.Name, http.MethodPut, path+"/mappers/"+url.PathEscape(m.ID), w)
		}
		if err != nil {
			return changed, err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(want)) {
		if err := do(name, http.MethodPost, path+"/mappers", want[name]); err != nil {
			return changed, err
		}
	}
	return changed, nil
}
