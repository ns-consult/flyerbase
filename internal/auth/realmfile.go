package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
)

// A Keycloak realm kept as a file (docs/auth-api.md, "A realm as code").

// RealmFile is a realm in the form that Keycloak exports and imports, as far as
// ReadRealm takes it.
type RealmFile struct {
	Name     string
	settings kcObject
	scopes   []kcObject
	roles    []kcObject
	clients  []kcObject
	accounts []serviceAccount
	// providers are its identity providers, and mappers theirs.
	providers, mappers []kcObject
	profile            kcObject
	// scoped are the roles of one client that another's tokens may have.
	scoped map[string][]scoped
}

type scoped struct {
	Client string   `json:"client"`
	Roles  []string `json:"roles"`
}

// kcObject is an object of the admin API. What the file doesn't name stays as it is.
type kcObject map[string]any

func (o kcObject) str(name string) string { s, _ := o[name].(string); return s }

// serviceAccount is what the service account of a client may do.
type serviceAccount struct {
	Client      string              `json:"serviceAccountClientId"`
	ClientRoles map[string][]string `json:"clientRoles"`
	RealmRoles  []string            `json:"realmRoles"`
}

const profileProvider = "org.keycloak.userprofile.UserProfileProvider"

// envName is a variable in the file. Keycloak has names like ${client_account} of its own.
var envName = regexp.MustCompile(`\$\{([A-Z][A-Z0-9_]*)\}`)

// ReadRealm reads a realm. ${NAME} in a text stands for the variable that env has.
// Whatever Sync can't bring about is an error.
func ReadRealm(r io.Reader, env func(string) (string, bool)) (*RealmFile, error) {
	var all map[string]any
	if err := json.NewDecoder(r).Decode(&all); err != nil {
		return nil, fmt.Errorf("realm: %w", err)
	}
	var missing []string
	all, _ = expand(all, func(name string) string {
		v, ok := env(name)
		if !ok && !slices.Contains(missing, name) {
			missing = append(missing, name)
		}
		return v
	}).(map[string]any)
	if len(missing) > 0 {
		slices.Sort(missing)
		return nil, fmt.Errorf("realm: not set: %s", strings.Join(missing, ", "))
	}
	f := &RealmFile{settings: kcObject{}}
	for _, name := range slices.Sorted(maps.Keys(all)) {
		var err error
		v := all[name]
		switch name {
		case "id", "keycloakVersion", "defaultRole", "notBefore": // an export has them
		case "realm":
			f.Name, _ = v.(string)
		case "clients":
			f.clients, err = objects(v, "clientId")
		case "clientScopes":
			f.scopes, err = objects(v, "name")
		case "identityProviders":
			f.providers, err = objects(v, "alias")
		case "identityProviderMappers":
			f.mappers, err = objects(v, "identityProviderAlias", "name")
		case "roles":
			roles, _ := v.(map[string]any)
			for kind := range roles {
				if kind != "realm" {
					return nil, fmt.Errorf("realm: roles.%s isn't supported, only roles.realm", kind)
				}
			}
			f.roles, err = objects(roles["realm"], "name")
			for _, r := range f.roles {
				if r["composite"] == true || r["composites"] != nil {
					return nil, fmt.Errorf("realm: role %s: composite roles aren't supported", r.str("name"))
				}
			}
		case "users":
			f.accounts, err = serviceAccounts(v)
		case "components":
			f.profile, err = userProfile(v)
		case "clientScopeMappings":
			b, _ := json.Marshal(v)
			dec := json.NewDecoder(bytes.NewReader(b))
			dec.DisallowUnknownFields()
			err = dec.Decode(&f.scoped)
		case "groups", "authenticationFlows", "authenticatorConfig", "requiredActions", "scopeMappings",
			"defaultDefaultClientScopes", "defaultOptionalClientScopes", "federatedUsers", "userFederationProviders", "userFederationMappers",
			"organizations", "defaultRoles", "defaultGroups", "clientTemplates", "oauthClients", "workflows":
			err = errors.New("isn't supported")
		default:
			f.settings[name] = v
		}
		if err != nil {
			return nil, fmt.Errorf("realm: %s: %w", name, err)
		}
	}
	if _, ok := f.settings["enabled"]; !ok { // or one that was made halfway would stay off
		f.settings["enabled"] = true
	}
	if f.Name == "" || f.Name == "master" || strings.ContainsAny(f.Name, "/?#%") {
		return nil, fmt.Errorf("realm: its name is %q", f.Name)
	}
	return f, nil
}

func expand(v any, env func(string) string) any {
	switch v := v.(type) {
	case string:
		return envName.ReplaceAllStringFunc(v, func(s string) string { return env(s[2 : len(s)-1]) })
	case []any:
		for i := range v {
			v[i] = expand(v[i], env)
		}
	case map[string]any:
		for k := range v {
			v[k] = expand(v[k], env)
		}
	}
	return v
}

// objects reads a list whose items have the names in keys, each item once.
func objects(v any, keys ...string) ([]kcObject, error) {
	list, ok := v.([]any)
	if !ok && v != nil {
		return nil, errors.New("isn't a list")
	}
	seen := map[string]bool{}
	out := make([]kcObject, 0, len(list))
	for i, x := range list {
		o, _ := x.(map[string]any)
		id := ""
		for _, k := range keys {
			if kcObject(o).str(k) == "" {
				return nil, fmt.Errorf("number %d has no %s", i+1, k)
			}
			id += "/" + kcObject(o).str(k)
		}
		if seen[id] {
			return nil, fmt.Errorf("%s is there twice", id[1:])
		}
		seen[id] = true
		delete(o, "id")
		delete(o, "containerId")
		out = append(out, o)
	}
	return out, nil
}

func serviceAccounts(v any) ([]serviceAccount, error) {
	users, err := objects(v, "username")
	if err != nil {
		return nil, err
	}
	var out []serviceAccount
	for _, u := range users {
		if u.str("serviceAccountClientId") == "" {
			return nil, fmt.Errorf("%s is a person: only service accounts of clients can be in the file", u.str("username"))
		}
		b, _ := json.Marshal(u)
		var a serviceAccount
		if err := json.Unmarshal(b, &a); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// userProfile is the realm's user profile, which is a text inside a component.
func userProfile(v any) (kcObject, error) {
	comps, _ := v.(map[string]any)
	for kind := range comps {
		if kind != profileProvider {
			return nil, fmt.Errorf("%s isn't supported", kind)
		}
	}
	list, _ := comps[profileProvider].([]any)
	if len(list) != 1 {
		return nil, errors.New("one user profile is needed")
	}
	c, _ := list[0].(map[string]any)
	config, _ := c["config"].(map[string]any)
	texts, _ := config["kc.user.profile.config"].([]any)
	var out kcObject
	if len(texts) == 1 {
		s, _ := texts[0].(string)
		if err := json.Unmarshal([]byte(s), &out); err != nil {
			return nil, fmt.Errorf("kc.user.profile.config: %w", err)
		}
	}
	if out == nil {
		return nil, errors.New("kc.user.profile.config is missing")
	}
	return out, nil
}

// RealmAdmin signs in to the admin API of a Keycloak: as an administrator of the
// whole server, or as a client of the realm whose service account has the
// realm-management role realm-admin. Only the first can make a realm.
type RealmAdmin struct {
	// URL is Keycloak's own, without /realms.
	URL                    string
	User, Password         string
	ClientID, ClientSecret string
	HTTP                   *http.Client

	token string
	until time.Time
}

// RealmChange is what Sync did, or would do.
type RealmChange struct {
	// What is "realm", "client web" and the like.
	What string `json:"what"`
	// Did is "created", "updated", or NotInFile for a client or a provider that
	// the realm has besides. That one stays.
	Did    string   `json:"did"`
	Fields []string `json:"fields,omitempty"`
}

// NotInFile is what RealmChange.Did says of something that the realm has besides.
const NotInFile = "not in the file"

type realmSync struct {
	a       *RealmAdmin
	f       *RealmFile
	dry     bool
	changes []RealmChange
}

func (s *realmSync) did(what, did string, fields ...string) {
	if did == "updated" && len(fields) == 0 {
		return
	}
	s.changes = append(s.changes, RealmChange{what, did, fields})
}

// Sync makes the realm have what the file says, and returns what it changed. What the file
// doesn't name stays. With dry it changes nothing.
func (a *RealmAdmin) Sync(ctx context.Context, f *RealmFile, dry bool) ([]RealmChange, error) {
	s := &realmSync{a: a, f: f, dry: dry}
	err := s.run(ctx)
	return s.changes, err
}

func (s *realmSync) run(ctx context.Context) error {
	var have kcObject
	status, err := s.call(ctx, http.MethodGet, "", nil, &have)
	if err != nil && status != http.StatusNotFound {
		return err
	}
	if status == http.StatusNotFound {
		s.did("realm", "created")
		if s.dry {
			for _, c := range s.f.clients {
				s.did("client "+c.str("clientId"), "created")
			}
			for _, p := range s.f.providers {
				s.did("provider "+p.str("alias"), "created")
			}
			return nil
		}
		// Nobody signs in until all of it is there: the settings come last.
		if _, err := s.a.call(ctx, s.f.Name, http.MethodPost, "/admin/realms", kcObject{"realm": s.f.Name, "enabled": false}, nil); err != nil {
			return err
		}
	}
	for _, step := range []func(context.Context) error{s.clientScopes, s.realmRoles, s.realmClients, s.scopeMappings, s.serviceAccounts, s.identityProviders, s.userProfile} {
		if err := step(ctx); err != nil {
			return err
		}
	}
	return s.realmSettings(ctx, status == http.StatusNotFound)
}

func (s *realmSync) realmSettings(ctx context.Context, created bool) error {
	var have kcObject
	if _, err := s.call(ctx, http.MethodGet, "", nil, &have); err != nil {
		return err
	}
	fields, err := s.put(ctx, "", "", have, s.f.settings)
	if !created {
		s.did("realm", "updated", fields...)
	}
	return err
}

// put writes want over have, at path, and returns the names of what differed. It reads the
// result again: the admin API answers yes to some settings that it doesn't take.
func (s *realmSync) put(ctx context.Context, what, path string, have, want kcObject) ([]string, error) {
	fields, secret := differ(have, want)
	if s.dry || len(fields) == 0 && !secret {
		return fields, nil
	}
	if _, err := s.call(ctx, http.MethodPut, path, merge(have, want), nil); err != nil {
		return fields, err
	}
	var now kcObject
	if _, err := s.call(ctx, http.MethodGet, path, nil, &now); err != nil {
		return fields, err
	}
	if left, _ := differ(now, want); len(left) > 0 {
		return fields, fmt.Errorf("keycloak: %sdidn't take %s", strings.TrimPrefix(what+": ", ": "), strings.Join(left, ", "))
	}
	return fields, nil
}

// named syncs a list of objects that the admin API has under base, each at its id. key is
// the field that names one.
func (s *realmSync) named(ctx context.Context, kind, base, key string, want []kcObject, skip []string, after func(ctx context.Context, what, id string, want kcObject) ([]string, error)) error {
	var list []kcObject
	if _, err := s.call(ctx, http.MethodGet, base, nil, &list); err != nil {
		return err
	}
	for _, w := range want {
		what := kind + " " + w.str(key)
		w = maps.Clone(w)
		full := maps.Clone(w)
		for _, k := range skip {
			delete(w, k)
		}
		find := func() (kcObject, bool) {
			i := slices.IndexFunc(list, func(h kcObject) bool { return h.str(key) == w.str(key) })
			if i < 0 {
				return nil, false
			}
			return list[i], true
		}
		have, there := find()
		if !there {
			s.did(what, "created")
			if s.dry {
				continue
			}
			if _, err := s.call(ctx, http.MethodPost, base, w, nil); err != nil {
				return fmt.Errorf("%s: %w", what, err)
			}
			if _, err := s.call(ctx, http.MethodGet, base, nil, &list); err != nil {
				return err
			}
			if have, there = find(); !there {
				return fmt.Errorf("%s: keycloak made it and doesn't list it", what)
			}
		}
		fields, err := s.put(ctx, what, base+"/"+url.PathEscape(have.str("id")), have, w)
		if err == nil && after != nil {
			var more []string
			more, err = after(ctx, what, have.str("id"), full)
			fields = append(fields, more...)
		}
		if there && !s.justCreated(what) {
			s.did(what, "updated", fields...)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
	}
	return nil
}

func (s *realmSync) justCreated(what string) bool {
	return slices.ContainsFunc(s.changes, func(c RealmChange) bool { return c.What == what && c.Did == "created" })
}

// protocolMappers syncs the mappers of a client or a client scope, which a change of the
// client itself leaves alone.
func (s *realmSync) protocolMappers(ctx context.Context, base string, want kcObject) ([]string, error) {
	mappers, err := objects(want["protocolMappers"], "name")
	if err != nil || len(mappers) == 0 {
		return nil, err
	}
	sub := &realmSync{a: s.a, f: s.f, dry: s.dry}
	err = sub.named(ctx, "mapper", base+"/protocol-mappers/models", "name", mappers, nil, nil)
	return names(sub.changes), err
}

func names(cs []RealmChange) (out []string) {
	for _, c := range cs {
		out = append(out, c.What)
	}
	return out
}

func (s *realmSync) clientScopes(ctx context.Context) error {
	if len(s.f.scopes) == 0 {
		return nil
	}
	return s.named(ctx, "client scope", "/client-scopes", "name", s.f.scopes, []string{"protocolMappers"},
		func(ctx context.Context, _, id string, want kcObject) ([]string, error) {
			return s.protocolMappers(ctx, "/client-scopes/"+id, want)
		})
}

func (s *realmSync) realmRoles(ctx context.Context) error {
	for _, r := range s.f.roles {
		what, path := "role "+r.str("name"), "/roles/"+url.PathEscape(r.str("name"))
		var have kcObject
		status, err := s.call(ctx, http.MethodGet, path, nil, &have)
		switch {
		case status == http.StatusNotFound:
			s.did(what, "created")
			if s.dry {
				continue
			}
			if _, err := s.call(ctx, http.MethodPost, "/roles", r, nil); err != nil {
				return err
			}
		case err != nil:
			return err
		default:
			fields, err := s.put(ctx, what, path, have, r)
			s.did(what, "updated", fields...)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// ownClients are those that Keycloak makes in every realm.
var ownClients = []string{"account", "account-console", "admin-cli", "broker", "realm-management", "security-admin-console"}

func (s *realmSync) realmClients(ctx context.Context) error {
	err := s.named(ctx, "client", "/clients", "clientId", s.f.clients, []string{"protocolMappers", "defaultClientScopes", "optionalClientScopes"},
		func(ctx context.Context, _, id string, want kcObject) ([]string, error) {
			base := "/clients/" + id
			fields, err := s.protocolMappers(ctx, base, want)
			for _, kind := range [][2]string{{"default", "optional"}, {"optional", "default"}} {
				if list, ok := want[kind[0]+"ClientScopes"].([]any); ok && err == nil {
					var changed bool
					if changed, err = s.scopesOf(ctx, base+"/"+kind[0]+"-client-scopes", base+"/"+kind[1]+"-client-scopes", list); changed {
						fields = append(fields, kind[0]+"ClientScopes")
					}
				}
			}
			return fields, err
		})
	if err != nil {
		return err
	}
	return s.others(ctx, "client", "/clients", "clientId", s.f.clients, func(id string) bool { return slices.Contains(ownClients, id) })
}

// others reports what the realm has and the file doesn't.
func (s *realmSync) others(ctx context.Context, kind, base, key string, want []kcObject, known func(string) bool) error {
	var list []kcObject
	if _, err := s.call(ctx, http.MethodGet, base, nil, &list); err != nil {
		return err
	}
	for _, h := range list {
		id := h.str(key)
		if !known(id) && !slices.ContainsFunc(want, func(w kcObject) bool { return w.str(key) == id }) {
			s.did(kind+" "+id, NotInFile)
		}
	}
	return nil
}

// scopesOf makes a client have just the scopes in want at path. A scope is either there or
// at other, never at both.
func (s *realmSync) scopesOf(ctx context.Context, path, other string, want []any) (changed bool, err error) {
	var have, all []kcObject
	if _, err := s.call(ctx, http.MethodGet, path, nil, &have); err != nil {
		return false, err
	}
	if _, err := s.call(ctx, http.MethodGet, "/client-scopes", nil, &all); err != nil {
		return false, err
	}
	for _, w := range want {
		if slices.ContainsFunc(have, func(h kcObject) bool { return h["name"] == w }) {
			continue
		}
		i := slices.IndexFunc(all, func(a kcObject) bool { return a["name"] == w })
		if i < 0 {
			if s.dry { // perhaps one that would be made
				changed = true
				continue
			}
			return changed, fmt.Errorf("there is no client scope %v", w)
		}
		if changed = true; !s.dry {
			if _, err := s.call(ctx, http.MethodDelete, other+"/"+all[i].str("id"), nil, nil); err != nil {
				return changed, err
			}
			if _, err := s.call(ctx, http.MethodPut, path+"/"+all[i].str("id"), nil, nil); err != nil {
				return changed, err
			}
		}
	}
	for _, h := range have {
		if slices.Contains(want, h["name"]) {
			continue
		}
		if changed = true; !s.dry {
			if _, err := s.call(ctx, http.MethodDelete, path+"/"+h.str("id"), nil, nil); err != nil {
				return changed, err
			}
		}
	}
	return changed, nil
}

// scopeMappings lets the clients' tokens have just the roles in the file, as far as it names
// the client that has the roles.
func (s *realmSync) scopeMappings(ctx context.Context) error {
	for _, owner := range slices.Sorted(maps.Keys(s.f.scoped)) {
		for _, m := range s.f.scoped[owner] {
			what := "scope of " + m.Client
			from, err := s.clientID(ctx, owner)
			var id string
			if err == nil {
				id, err = s.clientID(ctx, m.Client)
			}
			if err != nil {
				return fmt.Errorf("%s: %w", what, err)
			}
			if from == "" || id == "" {
				if s.dry {
					s.did(what, "created")
					continue
				}
				return fmt.Errorf("%s: there is no client %s or no client %s", what, m.Client, owner)
			}
			fields, err := s.grant(ctx, "/clients/"+id+"/scope-mappings/clients/"+from, "/clients/"+from+"/roles", m.Roles, func(string) bool { return false })
			s.did(what, "updated", fields...)
			if err != nil {
				return fmt.Errorf("%s: %w", what, err)
			}
		}
	}
	return nil
}

// serviceAccounts gives the clients' service accounts just the roles in the file, as far as
// it names the client that has the roles.
func (s *realmSync) serviceAccounts(ctx context.Context) error {
	for _, a := range s.f.accounts {
		what := "service account of " + a.Client
		id, err := s.clientID(ctx, a.Client)
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		if id == "" {
			if s.dry && slices.ContainsFunc(s.f.clients, func(c kcObject) bool { return c["clientId"] == a.Client }) {
				s.did(what, "created")
				continue
			}
			return fmt.Errorf("%s: there is no such client", what)
		}
		var user kcObject
		if status, err := s.call(ctx, http.MethodGet, "/clients/"+id+"/service-account-user", nil, &user); err != nil {
			if s.dry && status/100 == 4 {
				s.did(what, "created")
				continue
			}
			return fmt.Errorf("%s: %w", what, err)
		}
		base := "/users/" + user.str("id") + "/role-mappings"
		var fields []string
		if a.RealmRoles != nil {
			changed, err := s.grant(ctx, base+"/realm", "/roles", a.RealmRoles, func(n string) bool { return n == "default-roles-"+strings.ToLower(s.f.Name) })
			if err != nil {
				return fmt.Errorf("%s: %w", what, err)
			}
			fields = append(fields, changed...)
		}
		for _, of := range slices.Sorted(maps.Keys(a.ClientRoles)) {
			owner, err := s.clientID(ctx, of)
			if err == nil && owner == "" {
				err = fmt.Errorf("there is no client %s", of)
			}
			var changed []string
			if err == nil {
				changed, err = s.grant(ctx, base+"/clients/"+owner, "/clients/"+owner+"/roles", a.ClientRoles[of], func(string) bool { return false })
			}
			if err != nil {
				return fmt.Errorf("%s: %w", what, err)
			}
			fields = append(fields, changed...)
		}
		s.did(what, "updated", fields...)
	}
	return nil
}

func (s *realmSync) grant(ctx context.Context, path, roles string, want []string, keep func(string) bool) (fields []string, err error) {
	var have []kcObject
	if _, err := s.call(ctx, http.MethodGet, path, nil, &have); err != nil {
		return nil, err
	}
	var add, drop []kcObject
	for _, w := range want {
		if slices.ContainsFunc(have, func(h kcObject) bool { return h["name"] == w }) {
			continue
		}
		fields = append(fields, "+"+w)
		var role kcObject
		if _, err := s.call(ctx, http.MethodGet, roles+"/"+url.PathEscape(w), nil, &role); err != nil && !s.dry {
			return fields, fmt.Errorf("role %s: %w", w, err)
		}
		add = append(add, role)
	}
	for _, h := range have {
		if n := h.str("name"); !slices.Contains(want, n) && !keep(n) {
			fields, drop = append(fields, "-"+n), append(drop, h)
		}
	}
	if s.dry {
		return fields, nil
	}
	if len(add) > 0 {
		if _, err := s.call(ctx, http.MethodPost, path, add, nil); err != nil {
			return fields, err
		}
	}
	if len(drop) > 0 {
		_, err = s.call(ctx, http.MethodDelete, path, drop, nil)
	}
	return fields, err
}

func (s *realmSync) clientID(ctx context.Context, name string) (string, error) {
	var list []kcObject
	if _, err := s.call(ctx, http.MethodGet, "/clients?clientId="+url.QueryEscape(name), nil, &list); err != nil || len(list) == 0 {
		return "", err
	}
	return list[0].str("id"), nil
}

func (s *realmSync) identityProviders(ctx context.Context) error {
	for _, p := range s.f.providers {
		alias := p.str("alias")
		what, path := "provider "+alias, providersPath+"/"+url.PathEscape(alias)
		var have kcObject
		status, err := s.call(ctx, http.MethodGet, path, nil, &have)
		if err != nil && status != http.StatusNotFound {
			return err
		}
		created := status == http.StatusNotFound
		if created {
			s.did(what, "created")
			if s.dry {
				continue
			}
			if _, err := s.call(ctx, http.MethodPost, providersPath, p, nil); err != nil {
				return fmt.Errorf("%s: %w", what, err)
			}
		}
		sub := &realmSync{a: s.a, f: s.f, dry: s.dry}
		var fields []string
		if !created {
			if fields, err = s.put(ctx, what, path, have, p); err != nil {
				return fmt.Errorf("%s: %w", what, err)
			}
		}
		var mappers []kcObject
		for _, m := range s.f.mappers {
			if m["identityProviderAlias"] == alias {
				mappers = append(mappers, m)
			}
		}
		if len(mappers) > 0 {
			if err := sub.named(ctx, "mapper", path+"/mappers", "name", mappers, nil, nil); err != nil {
				return fmt.Errorf("%s: %w", what, err)
			}
		}
		if !created {
			s.did(what, "updated", append(fields, names(sub.changes)...)...)
		}
	}
	for _, m := range s.f.mappers {
		if !slices.ContainsFunc(s.f.providers, func(p kcObject) bool { return p["alias"] == m["identityProviderAlias"] }) {
			return fmt.Errorf("mapper %s: the file has no provider %s", m.str("name"), m.str("identityProviderAlias"))
		}
	}
	// `flyerbase providers` keeps the ones of customers.
	return s.others(ctx, "provider", providersPath+"?max=1000", "alias", s.f.providers, providerID.MatchString)
}

func (s *realmSync) userProfile(ctx context.Context) error {
	if s.f.profile == nil {
		return nil
	}
	var have kcObject
	if _, err := s.call(ctx, http.MethodGet, "/users/profile", nil, &have); err != nil {
		return err
	}
	// It is one text in the file, so what isn't in it goes.
	if fields, _ := differ(have, s.f.profile); len(fields) == 0 {
		return nil
	}
	s.did("user profile", "updated", "attributes")
	if s.dry {
		return nil
	}
	_, err := s.call(ctx, http.MethodPut, "/users/profile", s.f.profile, nil)
	return err
}

// masked is what the admin API shows of a secret.
const masked = "**********"

// differ names the fields of want that have lacks or has otherwise. secret reports that
// want has a secret that can't be compared.
func differ(have, want map[string]any) (fields []string, secret bool) {
	for _, name := range slices.Sorted(maps.Keys(want)) {
		h, w := have[name], want[name]
		wm, isMap := w.(map[string]any)
		hm, _ := h.(map[string]any)
		switch {
		case h == masked && w != nil && w != "":
			secret = true
		case isMap:
			sub, sec := differ(hm, wm)
			secret = secret || sec
			for _, f := range sub {
				fields = append(fields, name+"."+f)
			}
		case !alike(h, w):
			fields = append(fields, name)
		}
	}
	return fields, secret
}

func alike(h, w any) bool {
	if h == nil || w == nil { // the admin API leaves out what is empty
		v := h
		if v == nil {
			v = w
		}
		return v == nil || v == "" || v == false || reflect.DeepEqual(v, []any{})
	}
	hl, ok := h.([]any)
	wl, ok2 := w.([]any)
	if !ok || !ok2 {
		return reflect.DeepEqual(h, w)
	}
	if len(hl) != len(wl) {
		return false
	}
	// Lists of names come back in any order.
	left := slices.Clone(hl)
	for _, x := range wl {
		i := slices.IndexFunc(left, func(y any) bool {
			ym, a := y.(map[string]any)
			xm, b := x.(map[string]any)
			if a && b {
				f, _ := differ(ym, xm)
				return len(f) == 0
			}
			return reflect.DeepEqual(x, y)
		})
		if i < 0 {
			return false
		}
		left = slices.Delete(left, i, i+1)
	}
	return true
}

func merge(have, want map[string]any) kcObject {
	out := kcObject{}
	maps.Copy(out, have)
	for k, w := range want {
		hm, a := have[k].(map[string]any)
		wm, b := w.(map[string]any)
		if a && b {
			out[k] = map[string]any(merge(hm, wm))
		} else {
			out[k] = w
		}
	}
	return out
}

// call asks the admin API for something of the file's realm.
func (s *realmSync) call(ctx context.Context, method, path string, body, out any) (int, error) {
	return s.a.call(ctx, s.f.Name, method, "/admin/realms/"+url.PathEscape(s.f.Name)+path, body, out)
}

func (a *RealmAdmin) call(ctx context.Context, realm, method, path string, body, out any) (int, error) {
	if err := a.signIn(ctx, realm); err != nil {
		return 0, err
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(a.URL, "/")+path, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Content-Type", "application/json")
	what, _, _ := strings.Cut(path, "?")
	resp, err := a.client().Do(req)
	if err != nil {
		return 0, fmt.Errorf("keycloak: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("keycloak: %s %s: %w", method, what, err)
	}
	if resp.StatusCode/100 != 2 {
		var why struct {
			Message     string `json:"errorMessage"`
			Error       string `json:"error"`
			Description string `json:"error_description"`
		}
		_ = json.Unmarshal(raw, &why)
		text := strings.TrimSpace(why.Message + " " + why.Error + " " + why.Description)
		return resp.StatusCode, fmt.Errorf("keycloak: %s %s: %s %s", method, what, refusedAs(resp), text)
	}
	if out == nil {
		return resp.StatusCode, nil
	}
	// A slice's old maps must not keep their fields.
	reflect.ValueOf(out).Elem().SetZero()
	if err := json.Unmarshal(raw, out); err != nil {
		return resp.StatusCode, fmt.Errorf("keycloak: %s %s: %w", method, what, err)
	}
	return resp.StatusCode, nil
}

func (a *RealmAdmin) client() *http.Client {
	if a.HTTP != nil {
		return a.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (a *RealmAdmin) signIn(ctx context.Context, realm string) error {
	if time.Now().Before(a.until) {
		return nil
	}
	at, form := realm, url.Values{"grant_type": {"client_credentials"}, "client_id": {a.ClientID}, "client_secret": {a.ClientSecret}}
	if a.User != "" {
		at, form = "master", url.Values{"grant_type": {"password"}, "client_id": {"admin-cli"}, "username": {a.User}, "password": {a.Password}}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(a.URL, "/")+"/realms/"+url.PathEscape(at)+"/protocol/openid-connect/token",
		strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := a.client().Do(req)
	if err != nil {
		return fmt.Errorf("keycloak: sign in: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out struct {
		Token     string `json:"access_token"`
		ExpiresIn int    `json:"expires_in"`
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("keycloak: sign in at realm %s: %s", at, resp.Status)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil || out.Token == "" {
		return fmt.Errorf("keycloak: sign in: no token: %w", err)
	}
	a.token, a.until = out.Token, time.Now().Add(time.Duration(out.ExpiresIn)*time.Second/2)
	return nil
}
