package auth_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/event"
)

type lookSomebodyUpFixture struct {
	*env
	admin string
}
type lookSomebodyUpJSON = map[string]any

func lookSomebodyUpWorkload(e *env, sa string) string {
	return e.call("/v1/token", 200, url.Values{
		"grant_type": {auth.GrantTokenExchange}, "subject_token_type": {auth.TokenTypeJWT},
		"subject_token": {e.cluster.token(e.t, sa, "flyerbase-auth", nil)},
	}, "", "").AccessToken
}

func newLookSomebodyUp(t *testing.T) *lookSomebodyUpFixture {
	e := setup(t)
	return &lookSomebodyUpFixture{e, lookSomebodyUpWorkload(e, sa4)}
}

func lookSomebodyUpOrigin() event.Origin {
	return event.Origin{AuthType: event.AuthSystem, AuthID: "lookup-fixture"}
}

func (f *lookSomebodyUpFixture) add(id, email string) auth.User {
	u := auth.User{UID: id, Email: email, CreatedAt: time.Unix(1700000000+rand.Int64N(1000000), 123000000).UTC(), Anonymous: email == ""}
	if !u.Anonymous {
		u.Providers = []auth.ProviderLink{{Issuer: "https://example.test", Subject: "p-" + id}, {Issuer: "https://second.test", Subject: "s-" + id}}
		u.DisplayName = "Renée " + id
		u.EmailVerified = true
		u.Roles = []string{"support", "writer"}
		u.Custom = map[string]any{"team": id, "active": true, "rank": float64(3)}
	}
	if err := f.svc.Dir.Create(f.t.Context(), &u, lookSomebodyUpOrigin()); err != nil {
		f.t.Fatal(err)
	}
	return u
}

func (f *lookSomebodyUpFixture) sequence() uint64 {
	st, err := f.js.Stream(f.t.Context(), f.svc.Dir.Stream())
	if err != nil {
		f.t.Fatal(err)
	}
	info, err := st.Info(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	return info.State.LastSeq
}

func (f *lookSomebodyUpFixture) post(token string, body lookSomebodyUpJSON) (int, []byte) {
	f.t.Helper()
	before := f.sequence()
	b, err := json.Marshal(body)
	if err != nil {
		f.t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(f.t.Context(), http.MethodPost, f.api.URL+"/v1/accounts:lookup", bytes.NewReader(b))
	if err != nil {
		f.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	if got := f.sequence(); got != before {
		f.t.Errorf("lookup wrote to the directory: %d to %d", before, got)
	}
	return resp.StatusCode, raw
}

func (f *lookSomebodyUpFixture) expect(query lookSomebodyUpJSON, want ...auth.User) {
	f.t.Helper()
	status, raw := f.post(f.admin, query)
	var reply map[string][]lookSomebodyUpJSON
	if status != 200 || json.Unmarshal(raw, &reply) != nil || len(reply) != 1 || reply["users"] == nil || len(reply["users"]) != len(want) {
		f.t.Fatalf("lookup %v: %d %s, want %d users", query, status, raw, len(want))
	}
	users := reply["users"]
	if _, batch := query["uids"]; batch {
		slices.SortFunc(users, func(a, b lookSomebodyUpJSON) int { return strings.Compare(fmt.Sprint(a["uid"]), fmt.Sprint(b["uid"])) })
		slices.SortFunc(want, func(a, b auth.User) int { return strings.Compare(a.UID, b.UID) })
	}
	for i, row := range users {
		u := want[i]
		fields := lookSomebodyUpJSON{
			"uid": u.UID, "anonymous": u.Anonymous, "email": u.Email,
			"emailVerified": u.EmailVerified, "displayName": u.DisplayName, "disabled": u.Disabled,
			"createdAt": u.CreatedAt.Format(time.RFC3339Nano), "roles": u.Roles, "claims": u.Custom,
			"providers": u.Providers,
		}
		if len(row) != len(fields) {
			f.t.Fatalf("unexpected fields for %s: %v", u.UID, row)
		}
		for key, val := range fields {
			got, present := row[key]
			if !present {
				f.t.Fatalf("%s missing %s", u.UID, key)
			}
			if key == "createdAt" {
				stamp, err := time.Parse(time.RFC3339Nano, fmt.Sprint(got))
				if err != nil || !stamp.Equal(u.CreatedAt) {
					f.t.Fatalf("%s createdAt %v want %s", u.UID, got, val)
				}
				continue
			}
			expected, _ := json.Marshal(val)
			actual, _ := json.Marshal(got)
			if string(expected) == "null" && (string(actual) == "[]" && key != "claims" || string(actual) == "{}" && key == "claims") {
				continue
			}
			var normalized any
			if err := json.Unmarshal(expected, &normalized); err != nil {
				f.t.Fatal(err)
			}
			if key == "roles" || key == "providers" {
				for _, v := range []any{normalized, got} {
					if list, ok := v.([]any); ok {
						slices.SortFunc(list, func(a, b any) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
					}
				}
			}
			if !reflect.DeepEqual(got, normalized) {
				f.t.Fatalf("%s %s = %v, want %v", u.UID, key, got, normalized)
			}
		}
	}
}

func TestLookSomebodyUpDemo(t *testing.T) {
	f := newLookSomebodyUp(t)
	f.add("invoice-8", "ana@example.test")
	query := lookSomebodyUpJSON{"uid": "invoice-8"}
	status, raw := f.post(f.admin, query)
	fmt.Println(`POST /v1/accounts:lookup {"uid":"invoice-8"}`)
	var result struct{ Users []auth.User }
	_ = json.Unmarshal(raw, &result)
	fmt.Printf("HTTP %d, %d users\n", status, len(result.Users))
	for _, u := range result.Users {
		fmt.Printf("%s %s\n", u.UID, u.Email)
	}
	if status != 200 || len(result.Users) != 1 || result.Users[0].UID != "invoice-8" || result.Users[0].Email != "ana@example.test" {
		t.Fatalf("unexpected lookup result %s", raw)
	}
}

func TestLookSomebodyUpProfiles(t *testing.T) {
	f := newLookSomebodyUp(t)
	id := fmt.Sprintf("u%d", rand.Uint64())
	u := f.add(id, "name@example.test")
	a := f.add(id+"x", "")
	f.expect(lookSomebodyUpJSON{"uid": id}, u)
	f.expect(lookSomebodyUpJSON{"uid": a.UID}, a)
	f.expect(lookSomebodyUpJSON{"uid": id + "-missing"})
	updated, err := f.svc.Dir.SetClaims(t.Context(), id, []string{"billing"}, map[string]any{"nested": map[string]any{"label": "test"}}, lookSomebodyUpOrigin())
	if err != nil {
		t.Fatal(err)
	}
	f.expect(lookSomebodyUpJSON{"uid": id}, *updated)
	disabled, err := f.svc.Dir.SetDisabled(t.Context(), id, true, lookSomebodyUpOrigin())
	if err != nil {
		t.Fatal(err)
	}
	f.expect(lookSomebodyUpJSON{"uid": id}, *disabled)
	f.expect(lookSomebodyUpJSON{"email": u.Email}, *disabled)
	f.expect(lookSomebodyUpJSON{"uids": []string{id, a.UID}}, *disabled, a)

	// An account upgraded from anonymous sign-in has upgradedAt in the directory,
	// which must not leak outside the ten public profile fields.
	anon := f.call("/v1/accounts:signInAnonymously", 200, nil, "", "")
	upMail := fmt.Sprintf("upgraded-%d@example.test", rand.Uint64())
	idTok := f.idp.token(t, "up-"+id, "flyerbase-app", map[string]any{"email": upMail, "email_verified": true, "name": "Upgraded"})
	f.call("/v1/accounts:link", 200, nil, anon.AccessToken, fmt.Sprintf(`{"idToken":%q}`, idTok))
	upgraded, err := f.svc.Dir.Get(t.Context(), anon.UID)
	if err != nil || upgraded.UpgradedAt == nil {
		t.Fatalf("expected upgraded account with upgradedAt: %+v %v", upgraded, err)
	}
	f.expect(lookSomebodyUpJSON{"uid": upgraded.UID}, *upgraded)
	f.expect(lookSomebodyUpJSON{"email": upMail}, *upgraded)
	f.expect(lookSomebodyUpJSON{"uids": []string{upgraded.UID}}, *upgraded)
}

func TestLookSomebodyUpEmail(t *testing.T) {
	f := newLookSomebodyUp(t)
	base := fmt.Sprintf("Client%d", rand.Uint64())
	mail := base + "@Example.Test"
	f.add("near-tag", base+"+tag@example.test")
	f.add("near-prefix", strings.ToLower(mail)+".co")
	f.add("near-suffix", "sub."+strings.ToLower(mail))
	f.add("near-middle", "pre-"+strings.ToLower(mail)+".org")
	var matches []auth.User
	for _, suffix := range []string{"z", "2", "10", "A"} {
		matches = append(matches, f.add(base+suffix, mail))
		mail = strings.ToLower(mail)
	}
	slices.SortFunc(matches, func(a, b auth.User) int { return strings.Compare(a.UID, b.UID) })
	f.expect(lookSomebodyUpJSON{"email": strings.ToUpper(mail)}, matches...)
	f.expect(lookSomebodyUpJSON{"email": mail}, matches...)
	for _, nonMatch := range []string{"x" + mail, base, "@example.test", mail[:len(mail)-1], mail[1:]} {
		f.expect(lookSomebodyUpJSON{"email": nonMatch})
	}
}

func TestLookSomebodyUpBatch(t *testing.T) {
	f := newLookSomebodyUp(t)
	var ids []string
	var profiles []auth.User
	for i := range 100 {
		id := fmt.Sprintf("u-%d-%d", i, rand.Uint64())
		ids = append(ids, id)
		profiles = append(profiles, f.add(id, ""))
	}
	f.expect(lookSomebodyUpJSON{"uids": []string{}})
	f.expect(lookSomebodyUpJSON{"uids": []string{ids[5], "missing", ids[0]}}, profiles[5], profiles[0])
	f.expect(lookSomebodyUpJSON{"uids": []string{"absent", "missing"}})
	f.expect(lookSomebodyUpJSON{"uids": ids}, profiles...)
	ids = append(ids, "extra")
	f.invalid(lookSomebodyUpJSON{"uids": ids})
}

func TestLookSomebodyUpErased(t *testing.T) {
	f := newLookSomebodyUp(t)
	mail := fmt.Sprintf("same%d@example.test", rand.Uint64())
	a := f.add("erase-me", mail)
	b := f.add("still-here", mail)
	f.expect(lookSomebodyUpJSON{"uid": a.UID}, a)
	// Hold erasure between the deletion marker and removal of old records.
	stream := f.svc.Dir.Stream()
	if _, err := f.js.CreateConsumer(t.Context(), stream, jetstream.ConsumerConfig{Durable: "slow", AckPolicy: jetstream.AckExplicitPolicy}); err != nil {
		t.Fatal(err)
	}
	out, err := f.svc.Dir.EraseUser(t.Context(), a.UID, lookSomebodyUpOrigin(), 200*time.Millisecond)
	if !errors.Is(err, auth.ErrReadersBehind) || !out.Deleted {
		t.Fatalf("mark deleted: %v %v", out, err)
	}
	f.expect(lookSomebodyUpJSON{"uid": a.UID})
	f.expect(lookSomebodyUpJSON{"uids": []string{a.UID, b.UID}}, b)
	f.expect(lookSomebodyUpJSON{"email": mail}, b)
	if err := f.js.DeleteConsumer(t.Context(), stream, "slow"); err != nil {
		t.Fatal(err)
	}
	out, err = f.svc.Dir.EraseUser(t.Context(), a.UID, lookSomebodyUpOrigin(), time.Second)
	if err != nil || out.Removed == 0 {
		t.Fatalf("erase: %v %v", out, err)
	}
	f.expect(lookSomebodyUpJSON{"uid": a.UID})
	f.expect(lookSomebodyUpJSON{"uids": []string{a.UID, b.UID}}, b)
	f.expect(lookSomebodyUpJSON{"email": mail}, b)
}

func (f *lookSomebodyUpFixture) invalid(q lookSomebodyUpJSON) {
	f.t.Helper()
	status, raw := f.post(f.admin, q)
	var message struct {
		Error string `json:"error"`
	}
	if status != 400 || json.Unmarshal(raw, &message) != nil || message.Error == "" {
		f.t.Fatalf("bad selector: got %d %s, want 400 with named error", status, raw)
	}
}

func TestLookSomebodyUpSelectors(t *testing.T) {
	f := newLookSomebodyUp(t)
	for _, q := range []lookSomebodyUpJSON{
		{}, {"uid": ""}, {"email": ""},
		{"uid": "u", "email": "x@example.test"},
		{"uid": "u", "uids": []string{"u"}},
		{"uid": "u", "uids": []string{}},
		{"email": "x@example.test", "uids": []string{"u"}},
		{"email": "x@example.test", "uids": []string{}},
		{"uid": "u", "email": "x@example.test", "uids": []string{"u"}},
		{"uid": "u", "email": "x@example.test", "uids": []string{}},
	} {
		f.invalid(q)
	}
}

func lookSomebodyUpTamper(tok string) string {
	parts := strings.Split(tok, ".")
	sig := []byte(parts[2])
	mid := len(sig) / 2
	if sig[mid] == 'A' {
		sig[mid] = 'B'
	} else {
		sig[mid] = 'A'
	}
	parts[2] = string(sig)
	return strings.Join(parts, ".")
}

func TestLookSomebodyUpAccess(t *testing.T) {
	f := newLookSomebodyUp(t)
	id := fmt.Sprintf("sample%d", rand.Uint64())
	u := f.add(id, id+"@example.test")
	f.expect(lookSomebodyUpJSON{"uid": u.UID}, u)
	person := f.call("/v1/accounts:signInAnonymously", 200, nil, "", "")
	claims, _ := payload(t, person.AccessToken)
	if _, err := f.svc.Dir.SetClaims(t.Context(), claims.Subject, []string{"admin"}, nil, lookSomebodyUpOrigin()); err != nil {
		t.Fatal(err)
	}
	refreshed := f.call("/v1/token", 200, url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {person.RefreshToken}}, "", "")

	// Forged admin workload token signed with an untrusted key.
	wrongKeys, err := auth.EphemeralKeys("attacker-1")
	if err != nil {
		t.Fatal(err)
	}
	forgedIssuer := &auth.Issuer{URL: f.svc.Issuer.URL, Audience: f.svc.Issuer.Audience, Keys: wrongKeys, TTL: 15 * time.Minute}
	forgedAdmin, _, err := forgedIssuer.Mint(auth.Claims{
		Claims: jwt.Claims{Subject: "admin"}, Kind: auth.KindWorkload, Roles: []string{auth.AdminRole},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Expired admin workload token signed with the real key.
	expiredIssuer := &auth.Issuer{
		URL: f.svc.Issuer.URL, Audience: f.svc.Issuer.Audience, Keys: f.svc.Issuer.Keys, TTL: 15 * time.Minute,
		Now: func() time.Time { return time.Now().Add(-time.Hour) },
	}
	expiredAdmin, _, err := expiredIssuer.Mint(auth.Claims{
		Claims: jwt.Claims{Subject: "admin"}, Kind: auth.KindWorkload, Roles: []string{auth.AdminRole},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Validly signed admin agent and on-behalf-of tokens that must be refused with 403.
	agentAdmin, _, err := f.svc.Issuer.Mint(auth.Claims{
		Claims: jwt.Claims{Subject: "extractor"}, Kind: auth.KindAgent, Roles: []string{auth.AdminRole}, AgentRevision: "extractor-r3",
	})
	if err != nil {
		t.Fatal(err)
	}
	oboAdminWorkload, _, err := f.svc.Issuer.Mint(auth.Claims{
		Claims: jwt.Claims{Subject: "admin"}, Kind: auth.KindWorkload, Roles: []string{auth.AdminRole},
		OnBehalfOf: u.UID, OnBehalfRoles: []string{auth.AdminRole},
	})
	if err != nil {
		t.Fatal(err)
	}
	oboAdminAgent, _, err := f.svc.Issuer.Mint(auth.Claims{
		Claims: jwt.Claims{Subject: "extractor"}, Kind: auth.KindAgent, Roles: []string{auth.AdminRole},
		OnBehalfOf: u.UID, OnBehalfRoles: []string{auth.AdminRole}, AgentRevision: "extractor-r3", Hops: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, who := range []struct {
		name   string
		token  string
		status int
	}{
		{"missing credentials", "", 401},
		{"malformed bearer", "not-a-jwt", 401},
		{"tampered admin signature", lookSomebodyUpTamper(f.admin), 401},
		{"forged admin token", forgedAdmin, 401},
		{"expired admin token", expiredAdmin, 401},
		{"refresh token", person.RefreshToken, 401},
		{"non-admin workload", lookSomebodyUpWorkload(f.env, sa3), 403},
		{"anonymous user", person.AccessToken, 403},
		{"user with admin role", refreshed.AccessToken, 403},
		{"admin agent", agentAdmin, 403},
		{"on-behalf-of admin workload", oboAdminWorkload, 403},
		{"on-behalf-of admin agent", oboAdminAgent, 403},
	} {
		for _, pair := range [][2]lookSomebodyUpJSON{
			{{"uid": u.UID}, {"uid": "absent"}},
			{{"email": u.Email}, {"email": "absent@example.test"}},
			{{"uids": []string{u.UID}}, {"uids": []string{"absent"}}},
		} {
			first, raw := f.post(who.token, pair[0])
			second, other := f.post(who.token, pair[1])
			if first != who.status || second != first || !bytes.Equal(raw, other) {
				t.Fatalf("%s: expected equivalent refusals %d; got %d %s and %d %s", who.name, who.status, first, raw, second, other)
			}
		}
	}
}
