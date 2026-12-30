package auth_test

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	mrand "math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/config"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/liveauth"
	"github.com/ns-consult/flyerbase/internal/messaging"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

type letPeopleInFromAFirebaseTenantKeys struct {
	rsaGood  *rsa.PrivateKey
	rsaOther *rsa.PrivateKey
	ec       *ecdsa.PrivateKey
	err      error
}

var (
	letPeopleInFromAFirebaseTenantKeyOnce sync.Once
	letPeopleInFromAFirebaseTenantKeySet  letPeopleInFromAFirebaseTenantKeys
)

func letPeopleInFromAFirebaseTenantGetKeys(t *testing.T) letPeopleInFromAFirebaseTenantKeys {
	t.Helper()
	letPeopleInFromAFirebaseTenantKeyOnce.Do(func() {
		g, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			letPeopleInFromAFirebaseTenantKeySet.err = err
			return
		}
		o, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			letPeopleInFromAFirebaseTenantKeySet.err = err
			return
		}
		ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			letPeopleInFromAFirebaseTenantKeySet.err = err
			return
		}
		letPeopleInFromAFirebaseTenantKeySet = letPeopleInFromAFirebaseTenantKeys{
			rsaGood: g, rsaOther: o, ec: ec,
		}
	})
	if letPeopleInFromAFirebaseTenantKeySet.err != nil {
		t.Fatal(letPeopleInFromAFirebaseTenantKeySet.err)
	}
	return letPeopleInFromAFirebaseTenantKeySet
}

func letPeopleInFromAFirebaseTenantRandWord(n int) string {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, n)
	for i := range b {
		b[i] = chars[mrand.IntN(len(chars))]
	}
	return string(b)
}

func letPeopleInFromAFirebaseTenantRSAJWK(kid string, pub *rsa.PublicKey) map[string]string {
	return map[string]string{
		"kty": "RSA",
		"kid": kid,
		"use": "sig",
		"alg": "RS256",
		"n":   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
	}
}

func letPeopleInFromAFirebaseTenantECJWK(kid string, encoded []byte) map[string]string {
	return map[string]string{
		"kty": "EC",
		"crv": "P-256",
		"kid": kid,
		"use": "sig",
		"alg": "ES256",
		"x":   base64.RawURLEncoding.EncodeToString(encoded[1:33]),
		"y":   base64.RawURLEncoding.EncodeToString(encoded[33:]),
	}
}

func letPeopleInFromAFirebaseTenantSignRS256(t *testing.T, key *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	h, err := json.Marshal(map[string]string{"alg": "RS256", "kid": kid, "typ": "JWT"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	in := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(p)
	digest := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func letPeopleInFromAFirebaseTenantSignES256(t *testing.T, key *ecdsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	h, err := json.Marshal(map[string]string{"alg": "ES256", "kid": kid, "typ": "JWT"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	in := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(p)
	digest := sha256.Sum256([]byte(in))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	var sig [64]byte
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return in + "." + base64.RawURLEncoding.EncodeToString(sig[:])
}

type letPeopleInFromAFirebaseTenantHarness struct {
	t          *testing.T
	js         jetstream.JetStream
	dir        *auth.Directory
	project    string
	env        string
	fbProject  string
	issuer     string
	audience   string
	keys       letPeopleInFromAFirebaseTenantKeys
	fbJWKS     *httptest.Server
	flyJWKS    *httptest.Server
	fbVerifier *authn.Verifier
}

func letPeopleInFromAFirebaseTenantNewHarness(t *testing.T, fbProject string) *letPeopleInFromAFirebaseTenantHarness {
	t.Helper()
	_, js := testenv.NATS(t)
	keys := letPeopleInFromAFirebaseTenantGetKeys(t)
	proj := "p-" + letPeopleInFromAFirebaseTenantRandWord(6)
	envName := "dev"
	dir := &auth.Directory{JS: js, Project: proj, Env: envName, Source: "//test/auth"}
	if err := dir.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}

	// The generated P-256 test key has a 65-byte uncompressed encoding.
	encoded, err := keys.ec.PublicKey.Bytes()
	if err != nil || len(encoded) != 65 || encoded[0] != 4 {
		t.Fatalf("unexpected P-256 public key encoding: %v", err)
	}
	fbJWKS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]string{
				letPeopleInFromAFirebaseTenantRSAJWK("fb-k1", &keys.rsaGood.PublicKey),
				letPeopleInFromAFirebaseTenantECJWK("ec-k1", encoded),
			},
		})
	}))
	t.Cleanup(fbJWKS.Close)

	flyJWKS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]string{
				letPeopleInFromAFirebaseTenantECJWK("fly-k1", encoded),
			},
		})
	}))
	t.Cleanup(flyJWKS.Close)

	iss := "https://auth." + proj + ".test"
	aud := "fb-" + proj + "-" + envName
	return &letPeopleInFromAFirebaseTenantHarness{
		t:          t,
		js:         js,
		dir:        dir,
		project:    proj,
		env:        envName,
		fbProject:  fbProject,
		issuer:     iss,
		audience:   aud,
		keys:       keys,
		fbJWKS:     fbJWKS,
		flyJWKS:    flyJWKS,
		fbVerifier: &authn.Verifier{Issuer: iss, Audience: aud, JWKSURL: flyJWKS.URL},
	}
}

func (h *letPeopleInFromAFirebaseTenantHarness) parseFlags(args ...string) *auth.FirebaseFlags {
	h.t.Helper()
	fs := flag.NewFlagSet("svc", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	f := auth.RegisterFirebaseFlags(fs)
	if err := fs.Parse(args); err != nil {
		h.t.Fatalf("parse flags %v: %v", args, err)
	}
	if err := f.Check(h.issuer); err != nil {
		h.t.Fatalf("check flags %v: %v", args, err)
	}
	return f
}

func (h *letPeopleInFromAFirebaseTenantHarness) authWith(viaApply bool, live caller.LiveDirectory, extraFlags ...string) (caller.Authenticator, caller.TokenVerifier) {
	h.t.Helper()
	args := append([]string{
		"-firebase-project=" + h.fbProject,
		"-firebase-jwks=" + h.fbJWKS.URL,
	}, extraFlags...)
	f := h.parseFlags(args...)
	a := caller.Authenticator{Live: live}
	if viaApply {
		f.Apply(&a, h.js, h.project, h.env, h.fbVerifier)
		return a, a.Verifier
	}
	v := f.Verifier(h.js, h.project, h.env, h.fbVerifier)
	a.Verifier = v
	return a, v
}

func (h *letPeopleInFromAFirebaseTenantHarness) firebaseClaims(sub, tenant string, over map[string]any) map[string]any {
	now := time.Now()
	fb := map[string]any{
		"sign_in_provider": "google.com",
		"identities":       map[string]any{},
	}
	if tenant != "" {
		fb["tenant"] = tenant
	}
	c := map[string]any{
		"iss":            authn.FirebaseIssuer(h.fbProject),
		"aud":            h.fbProject,
		"sub":            sub,
		"user_id":        sub,
		"auth_time":      now.Add(-2 * time.Minute).Unix(),
		"iat":            now.Add(-time.Minute).Unix(),
		"exp":            now.Add(time.Hour).Unix(),
		"email":          sub + "@example.com",
		"email_verified": true,
		"firebase":       fb,
	}
	for k, v := range over {
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
	}
	return c
}

func (h *letPeopleInFromAFirebaseTenantHarness) firebaseToken(sub, tenant string, over map[string]any) string {
	h.t.Helper()
	return letPeopleInFromAFirebaseTenantSignRS256(h.t, h.keys.rsaGood, "fb-k1", h.firebaseClaims(sub, tenant, over))
}

func (h *letPeopleInFromAFirebaseTenantHarness) flyerbaseToken(sub string, over map[string]any) string {
	h.t.Helper()
	now := time.Now()
	c := map[string]any{
		"iss":       h.issuer,
		"aud":       h.audience,
		"sub":       sub,
		"auth_time": now.Add(-time.Minute).Unix(),
		"iat":       now.Add(-time.Minute).Unix(),
		"exp":       now.Add(time.Hour).Unix(),
	}
	for k, v := range over {
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
	}
	return letPeopleInFromAFirebaseTenantSignES256(h.t, h.keys.ec, "fly-k1", c)
}

func letPeopleInFromAFirebaseTenantCallPrincipal(t *testing.T, a caller.Authenticator, tok string, headers map[string]string, rawQuery string) (caller.Principal, error) {
	t.Helper()
	target := "/"
	if rawQuery != "" {
		target += "?" + rawQuery
	}
	r := httptest.NewRequest(http.MethodGet, target, nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	return a.Principal(r)
}

func letPeopleInFromAFirebaseTenantWaitLive(t *testing.T, live *liveauth.Watcher, uid string, check func(caller.LiveUser, bool) bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		u, ok := live.Lookup(uid)
		if check(u, ok) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("live state for %q never reached %s (last ok=%v user=%+v)", uid, what, ok, u)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestLetPeopleInFromAFirebaseTenantFlags checks flag parsing and startup
// validation in FirebaseFlags and across all five services that accept
// Firebase ID tokens.
func TestLetPeopleInFromAFirebaseTenantFlags(t *testing.T) {
	proj := "fb-" + letPeopleInFromAFirebaseTenantRandWord(6)
	iss := "https://auth." + letPeopleInFromAFirebaseTenantRandWord(5) + ".test"
	t1 := "shop-" + letPeopleInFromAFirebaseTenantRandWord(5)
	t2 := "Depot-" + strings.ToUpper(letPeopleInFromAFirebaseTenantRandWord(2)) + letPeopleInFromAFirebaseTenantRandWord(3)
	t3 := "t9-" + letPeopleInFromAFirebaseTenantRandWord(4)

	parse := func(args ...string) (*auth.FirebaseFlags, error) {
		fs := flag.NewFlagSet("svc", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		f := auth.RegisterFirebaseFlags(fs)
		err := fs.Parse(args)
		return f, err
	}

	for _, tc := range []struct {
		name string
		iss  string
		args []string
	}{
		{"none", "", nil},
		{"project only", iss, []string{"-firebase-project=" + proj}},
		{"one tenant", iss, []string{"-firebase-project=" + proj, "-firebase-tenants=" + t1}},
		{"multiple tenants with mixed case and digits", iss, []string{"-firebase-project=" + proj, "-firebase-tenants=" + t1 + "," + t2 + "," + t3}},
		{"tenants and require", iss, []string{"-firebase-project=" + proj, "-firebase-tenants=" + t1 + "," + t2, "-require-firebase-tenant"}},
	} {
		f, err := parse(tc.args...)
		if err != nil {
			t.Fatalf("%s: parse %v failed: %v", tc.name, tc.args, err)
		}
		if err := f.Check(tc.iss); err != nil {
			t.Errorf("%s: Check(%q) = %v, want nil", tc.name, tc.iss, err)
		}
	}

	badCases := []struct {
		name      string
		iss       string
		args      []string
		wantFlags []string
	}{
		{"tenants without project", iss, []string{"-firebase-tenants=" + t1}, []string{"-firebase-tenants"}},
		{"tenants without project or issuer", "", []string{"-firebase-tenants=" + t1}, []string{"-firebase-tenants"}},
		{"tenants with project without issuer", "", []string{"-firebase-project=" + proj, "-firebase-tenants=" + t1}, []string{"-firebase-project"}},
		{"require without tenants", iss, []string{"-firebase-project=" + proj, "-require-firebase-tenant"}, []string{"-require-firebase-tenant"}},
		{"require without project or tenants", iss, []string{"-require-firebase-tenant"}, []string{"-require-firebase-tenant"}},
		{"require with empty tenants flag", iss, []string{"-firebase-project=" + proj, "-firebase-tenants=", "-require-firebase-tenant"}, []string{"-require-firebase-tenant"}},
		{"require and tenants without project", iss, []string{"-firebase-tenants=" + t1, "-require-firebase-tenant"}, []string{"-firebase-tenants", "-require-firebase-tenant"}},
		{"only comma", iss, []string{"-firebase-project=" + proj, "-firebase-tenants=,"}, []string{"-firebase-tenants"}},
		{"trailing comma", iss, []string{"-firebase-project=" + proj, "-firebase-tenants=" + t1 + ","}, []string{"-firebase-tenants"}},
		{"leading comma", iss, []string{"-firebase-project=" + proj, "-firebase-tenants=," + t1}, []string{"-firebase-tenants"}},
		{"middle empty", iss, []string{"-firebase-project=" + proj, "-firebase-tenants=" + t1 + ",," + t2}, []string{"-firebase-tenants"}},
		{"duplicate pair", iss, []string{"-firebase-project=" + proj, "-firebase-tenants=" + t1 + "," + t1}, []string{"-firebase-tenants"}},
		{"duplicate non-adjacent", iss, []string{"-firebase-project=" + proj, "-firebase-tenants=" + t1 + "," + t2 + "," + t1}, []string{"-firebase-tenants"}},
		{"dot in name", iss, []string{"-firebase-project=" + proj, "-firebase-tenants=" + t1 + ".sub"}, []string{"-firebase-tenants"}},
		{"underscore in name", iss, []string{"-firebase-project=" + proj, "-firebase-tenants=" + t1 + "_sub"}, []string{"-firebase-tenants"}},
		{"slash in name", iss, []string{"-firebase-project=" + proj, "-firebase-tenants=" + t1 + "/sub"}, []string{"-firebase-tenants"}},
		{"colon in name", iss, []string{"-firebase-project=" + proj, "-firebase-tenants=" + t1 + ":sub"}, []string{"-firebase-tenants"}},
		{"space in name", iss, []string{"-firebase-project=" + proj, "-firebase-tenants=" + t1 + " sub"}, []string{"-firebase-tenants"}},
		{"space before comma", iss, []string{"-firebase-project=" + proj, "-firebase-tenants=" + t1 + " ," + t2}, []string{"-firebase-tenants"}},
		{"space after comma", iss, []string{"-firebase-project=" + proj, "-firebase-tenants=" + t1 + ", " + t2}, []string{"-firebase-tenants"}},
		{"spaces only", iss, []string{"-firebase-project=" + proj, "-firebase-tenants=   "}, []string{"-firebase-tenants"}},
		{"star in name", iss, []string{"-firebase-project=" + proj, "-firebase-tenants=" + t1 + "*"}, []string{"-firebase-tenants"}},
		{"tilde in name", iss, []string{"-firebase-project=" + proj, "-firebase-tenants=" + t1 + "~1"}, []string{"-firebase-tenants"}},
		{"at in name", iss, []string{"-firebase-project=" + proj, "-firebase-tenants=" + t1 + "@x"}, []string{"-firebase-tenants"}},
		{"plus in name", iss, []string{"-firebase-project=" + proj, "-firebase-tenants=" + t1 + "+1"}, []string{"-firebase-tenants"}},
	}
	for _, tc := range badCases {
		f, err := parse(tc.args...)
		if err != nil {
			t.Fatalf("%s: parse %v failed: %v", tc.name, tc.args, err)
		}
		err = f.Check(tc.iss)
		if err == nil {
			t.Errorf("%s: Check(%q) succeeded, want error naming %v", tc.name, tc.iss, tc.wantFlags)
			continue
		}
		matched := false
		for _, wf := range tc.wantFlags {
			if strings.Contains(err.Error(), wf) {
				matched = true
				break
			}
		}
		if !matched {
			t.Errorf("%s: error %q does not name any of %v", tc.name, err.Error(), tc.wantFlags)
		}
	}

	// Build all five services once and verify each registers the flags and
	// stops at startup with an error naming the flag.
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	services := []string{
		"flyerbase-data",
		"flyerbase-realtime",
		"flyerbase-storage",
		"flyerbase-messaging",
		"flyerbase-config",
	}
	pkgs := make([]string, len(services))
	for i, s := range services {
		pkgs[i] = "./cmd/" + s
	}
	buildCtx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	buildCmd := exec.CommandContext(buildCtx, "go", append([]string{"build", "-ldflags=-s -w", "-o", binDir + string(os.PathSeparator)}, pkgs...)...)
	buildCmd.Dir = repoRoot
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build services: %v\n%s", err, out)
	}

	svcChecks := []struct {
		name     string
		args     []string
		wantFlag string
	}{
		{"tenants without project", []string{"-issuer=" + iss, "-firebase-tenants=" + t1}, "-firebase-tenants"},
		{"require without tenants", []string{"-issuer=" + iss, "-firebase-project=" + proj, "-require-firebase-tenant"}, "-require-firebase-tenant"},
		{"space after comma", []string{"-issuer=" + iss, "-firebase-project=" + proj, "-firebase-tenants=" + t1 + ", " + t2}, "-firebase-tenants"},
		{"dot in tenant", []string{"-issuer=" + iss, "-firebase-project=" + proj, "-firebase-tenants=" + t1 + ".bad"}, "-firebase-tenants"},
		{"duplicate tenant", []string{"-issuer=" + iss, "-firebase-project=" + proj, "-firebase-tenants=" + t1 + "," + t1}, "-firebase-tenants"},
		{"empty tenant", []string{"-issuer=" + iss, "-firebase-project=" + proj, "-firebase-tenants=" + t1 + ","}, "-firebase-tenants"},
	}

	for _, svc := range services {
		bin := filepath.Join(binDir, svc)
		helpOut, _ := exec.CommandContext(t.Context(), bin, "-help").CombinedOutput()
		if !strings.Contains(string(helpOut), "-firebase-tenants") || !strings.Contains(string(helpOut), "-require-firebase-tenant") {
			t.Errorf("%s -help missing tenant flags:\n%s", svc, helpOut)
		}
		for _, sc := range svcChecks {
			runCtx, runCancel := context.WithTimeout(t.Context(), 10*time.Second)
			cmd := exec.CommandContext(runCtx, bin, sc.args...)
			out, err := cmd.CombinedOutput()
			runCancel()
			if err == nil {
				t.Errorf("%s (%s): exited 0, want failure naming %s", svc, sc.name, sc.wantFlag)
				continue
			}
			text := string(out)
			if strings.Contains(text, "flag provided but not defined") {
				t.Errorf("%s (%s): flag not defined:\n%s", svc, sc.name, text)
				continue
			}
			if !strings.Contains(text, sc.wantFlag) {
				t.Errorf("%s (%s): output does not name %s:\n%s", svc, sc.name, sc.wantFlag, text)
			}
		}
	}
}

// TestLetPeopleInFromAFirebaseTenantAllowlist checks tenant allowlisting,
// default refusal without -firebase-tenants, -require-firebase-tenant,
// anonymous tenant sign-ins, both Verifier and Apply paths, WebSocket in-band
// authentication, and that Flyerbase's own tokens stay accepted.
func TestLetPeopleInFromAFirebaseTenantAllowlist(t *testing.T) {
	fbProj := "proj-" + letPeopleInFromAFirebaseTenantRandWord(6)
	h := letPeopleInFromAFirebaseTenantNewHarness(t, fbProj)

	t1 := "shop-" + letPeopleInFromAFirebaseTenantRandWord(5)
	t2 := "Depot-" + strings.ToUpper(letPeopleInFromAFirebaseTenantRandWord(2)) + letPeopleInFromAFirebaseTenantRandWord(3)
	tOther := "other-" + letPeopleInFromAFirebaseTenantRandWord(5)
	uid1 := "u-" + letPeopleInFromAFirebaseTenantRandWord(6)
	uid2 := "anon-" + letPeopleInFromAFirebaseTenantRandWord(6)
	flyUID := "fly-" + letPeopleInFromAFirebaseTenantRandWord(6)
	workID := "worker-" + letPeopleInFromAFirebaseTenantRandWord(5)

	tokT1 := h.firebaseToken(uid1, t1, map[string]any{"plan": "pro", "roles": []string{"member"}})
	tokT2 := h.firebaseToken(uid1, t2, nil)
	tokAnonT1 := h.firebaseToken(uid2, t1, map[string]any{
		"email": nil, "email_verified": nil,
		"firebase": map[string]any{"sign_in_provider": "anonymous", "tenant": t1},
	})
	tokUnlisted := h.firebaseToken(uid1, tOther, nil)
	tokPrefix := h.firebaseToken(uid1, t1[:len(t1)-1], nil)
	tokSuper := h.firebaseToken(uid1, t1+"-extra", nil)
	tokWrongCase := h.firebaseToken(uid1, strings.ToUpper(t1), nil)
	tokComma := h.firebaseToken(uid1, t1+","+t2, nil)
	tokProj := h.firebaseToken(uid1, "", nil)
	tokProjDotted := h.firebaseToken(t1+"."+uid1, "", nil)
	anonymous := map[string]any{"email": nil, "email_verified": nil, "firebase": map[string]any{"sign_in_provider": "anonymous"}}
	anonProject := h.firebaseToken(uid2, "", anonymous)
	anonCollision := h.firebaseToken(t1+"."+uid2, "", anonymous)
	dottedUID := uid1 + ".profile.v2"
	dottedProject := h.firebaseToken(t2+"."+dottedUID, "", nil)
	dottedTenant := h.firebaseToken(dottedUID, t2, nil)
	tokProjEmptyTenant := h.firebaseToken(uid1, "", map[string]any{
		"firebase": map[string]any{"sign_in_provider": "google.com", "tenant": ""},
	})
	tokProjNoFirebase := h.firebaseToken(uid1, "", map[string]any{"firebase": nil})
	tokFlyUser := h.flyerbaseToken(flyUID, map[string]any{"roles": []string{"admin"}})
	tokFlyWork := h.flyerbaseToken(workID, map[string]any{"kind": "workload", "roles": []string{"svc"}})

	for _, viaApply := range []bool{false, true} {
		mode := "Verifier"
		if viaApply {
			mode = "Apply"
		}
		t.Run(mode, func(t *testing.T) {
			// 1. Neither tenant flag set: behavior is unchanged.
			plain, _ := h.authWith(viaApply, nil)
			if p, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, plain, tokProj, nil, ""); err != nil || p.ID != uid1 || p.UID != uid1 {
				t.Fatalf("no-flag project token: p=%+v err=%v", p, err)
			}
			if p, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, plain, tokProjDotted, nil, ""); err != nil || p.ID != t1+"."+uid1 {
				t.Fatalf("no-flag dotted project token: p=%+v err=%v", p, err)
			}
			if _, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, plain, tokT1, nil, ""); !errors.Is(err, caller.ErrUnauthenticated) {
				t.Fatalf("no-flag tenant token: err=%v, want ErrUnauthenticated", err)
			}
			if p, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, plain, tokFlyUser, nil, ""); err != nil || p.ID != flyUID {
				t.Fatalf("no-flag Flyerbase token: p=%+v err=%v", p, err)
			}

			// 2. -firebase-tenants=t1,t2 without -require-firebase-tenant.
			listed, _ := h.authWith(viaApply, nil, "-firebase-tenants="+t1+","+t2)
			p1, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, listed, tokT1, nil, "")
			if err != nil {
				t.Fatalf("listed tenant t1 refused: %v", err)
			}
			if p1.ID != t1+"."+uid1 || p1.UID != uid1 || p1.AuthType != event.AuthUser || !slices.Equal(p1.Roles, []string{"member"}) {
				t.Fatalf("t1 principal = %+v", p1)
			}
			if p1.Token["plan"] != "pro" {
				t.Fatalf("t1 custom claim lost: %v", p1.Token)
			}
			p2, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, listed, tokT2, nil, "")
			if err != nil || p2.ID != t2+"."+uid1 || p2.UID != uid1 || p2.AuthType != event.AuthUser {
				t.Fatalf("listed tenant t2: p=%+v err=%v", p2, err)
			}
			pa, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, listed, tokAnonT1, nil, "")
			if err != nil || pa.ID != t1+"."+uid2 || pa.UID != uid2 || pa.AuthType != event.AuthAnonymous {
				t.Fatalf("anonymous tenant user: p=%+v err=%v", pa, err)
			}
			for name, badTok := range map[string]string{
				"unlisted":   tokUnlisted,
				"prefix":     tokPrefix,
				"super":      tokSuper,
				"wrong case": tokWrongCase,
				"comma list": tokComma,
			} {
				if _, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, listed, badTok, nil, ""); !errors.Is(err, caller.ErrUnauthenticated) {
					t.Errorf("%s tenant token: err=%v, want ErrUnauthenticated", name, err)
				}
			}
			if p, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, listed, tokProj, nil, ""); err != nil || p.ID != uid1 || p.UID != uid1 {
				t.Fatalf("project token with tenants listed: p=%+v err=%v", p, err)
			}
			if p, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, listed, tokFlyUser, nil, ""); err != nil || p.ID != flyUID {
				t.Fatalf("Flyerbase token with tenants listed: p=%+v err=%v", p, err)
			}
			// The namespace is the exact, case-sensitive first component.
			for label, token := range map[string]string{
				"project collision":     tokProjDotted,
				"dotted user collision": dottedProject,
				"anonymous collision":   anonCollision,
			} {
				if _, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, listed, token, nil, ""); !errors.Is(err, caller.ErrUnauthenticated) {
					t.Errorf("%s: want refused, got %v", label, err)
				}
				if _, _, err := listed.PrincipalFromToken(t.Context(), token); !errors.Is(err, caller.ErrUnauthenticated) {
					t.Errorf("%s in-band: want refused, got %v", label, err)
				}
			}
			for _, id := range []string{"prefix-" + t1 + "." + uid1, "first." + t2 + "." + uid2, strings.ToUpper(t1) + "." + uid1, strings.ToLower(t2) + "." + dottedUID} {
				p, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, listed, h.firebaseToken(id, "", nil), nil, "")
				if err != nil || p.ID != id || p.UID != id {
					t.Errorf("distinct project id %q changed to %q/%q, err=%v", id, p.ID, p.UID, err)
				}
			}
			if p, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, listed, dottedTenant, nil, ""); err != nil || p.ID != t2+"."+dottedUID || p.UID != dottedUID {
				t.Errorf("dotted tenant uid got %q/%q, err=%v", p.ID, p.UID, err)
			}
			if p, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, listed, anonProject, nil, ""); err != nil || p.ID != uid2 {
				t.Errorf("project anonymous uid got %q, err=%v", p.ID, err)
			}
			// In-band WebSocket authentication path.
			if p, _, err := listed.PrincipalFromToken(t.Context(), tokT1); err != nil || p.ID != t1+"."+uid1 || p.UID != uid1 {
				t.Fatalf("WS PrincipalFromToken t1: p=%+v err=%v", p, err)
			}
			if _, _, err := listed.PrincipalFromToken(t.Context(), tokUnlisted); !errors.Is(err, caller.ErrUnauthenticated) {
				t.Fatalf("WS PrincipalFromToken unlisted: err=%v, want ErrUnauthenticated", err)
			}
			if p, _, err := listed.PrincipalFromToken(t.Context(), tokProj); err != nil || p.ID != uid1 {
				t.Fatalf("WS PrincipalFromToken project: p=%+v err=%v", p, err)
			}

			// 3. -firebase-tenants=t1,t2 -require-firebase-tenant.
			reqAuth, _ := h.authWith(viaApply, nil, "-firebase-tenants="+t1+","+t2, "-require-firebase-tenant")
			if p, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, reqAuth, tokT1, nil, ""); err != nil || p.ID != t1+"."+uid1 || p.UID != uid1 {
				t.Fatalf("require-tenant t1: p=%+v err=%v", p, err)
			}
			if p, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, reqAuth, tokT2, nil, ""); err != nil || p.ID != t2+"."+uid1 || p.UID != uid1 {
				t.Fatalf("require-tenant t2: p=%+v err=%v", p, err)
			}
			for name, badTok := range map[string]string{
				"unlisted":           tokUnlisted,
				"project no tenant":  tokProj,
				"project anonymous":  anonProject,
				"project empty":      tokProjEmptyTenant,
				"project no fb":      tokProjNoFirebase,
				"project dotted uid": tokProjDotted,
			} {
				if _, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, reqAuth, badTok, nil, ""); !errors.Is(err, caller.ErrUnauthenticated) {
					t.Errorf("require-tenant %s: err=%v, want ErrUnauthenticated", name, err)
				}
			}
			// Flyerbase's own tokens are still accepted with -require-firebase-tenant.
			if p, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, reqAuth, tokFlyUser, nil, ""); err != nil || p.ID != flyUID || p.AuthType != event.AuthUser {
				t.Fatalf("require-tenant Flyerbase user token: p=%+v err=%v", p, err)
			}
			if p, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, reqAuth, tokFlyWork, nil, ""); err != nil || p.ID != workID || p.AuthType != event.AuthWorkload {
				t.Fatalf("require-tenant Flyerbase workload token: p=%+v err=%v", p, err)
			}
			if _, _, err := reqAuth.PrincipalFromToken(t.Context(), tokProj); !errors.Is(err, caller.ErrUnauthenticated) {
				t.Fatalf("WS require-tenant project token: err=%v, want ErrUnauthenticated", err)
			}
			if p, _, err := reqAuth.PrincipalFromToken(t.Context(), tokFlyUser); err != nil || p.ID != flyUID {
				t.Fatalf("WS require-tenant Flyerbase token: p=%+v err=%v", p, err)
			}
		})
	}
}

// TestLetPeopleInFromAFirebaseTenantVerificationOrder checks that only the
// Google-signed firebase.tenant claim names a tenant, and that it is looked at
// only after signature, project (aud), issuer (iss) and times (exp, nbf, iat,
// auth_time) have passed.
func TestLetPeopleInFromAFirebaseTenantVerificationOrder(t *testing.T) {
	fbProj := "proj-" + letPeopleInFromAFirebaseTenantRandWord(6)
	otherProj := "other-" + letPeopleInFromAFirebaseTenantRandWord(6)
	h := letPeopleInFromAFirebaseTenantNewHarness(t, fbProj)

	t1 := "shop-" + letPeopleInFromAFirebaseTenantRandWord(5)
	t2 := "depot-" + letPeopleInFromAFirebaseTenantRandWord(5)
	tOther := "unlisted-" + letPeopleInFromAFirebaseTenantRandWord(5)
	uid := "u-" + letPeopleInFromAFirebaseTenantRandWord(6)

	listedAuth, listedVer := h.authWith(false, nil, "-firebase-tenants="+t1+","+t2)
	reqAuth, reqVer := h.authWith(false, nil, "-firebase-tenants="+t1+","+t2, "-require-firebase-tenant")

	// Part A: Nothing other than firebase.tenant can name a tenant.
	tokTopTenant := h.firebaseToken(uid, "", map[string]any{"tenant": t1})
	tokTopTenantID := h.firebaseToken(uid, "", map[string]any{"tenant_id": t1})
	tokNestedTenantID := h.firebaseToken(uid, "", map[string]any{
		"firebase": map[string]any{"sign_in_provider": "google.com", "tenant_id": t1},
	})
	tokUnlistedPlusTop := h.firebaseToken(uid, tOther, map[string]any{"tenant": t1})
	tokT1PlusTopT2 := h.firebaseToken(uid, t1, map[string]any{"tenant": t2})
	tokProj := h.firebaseToken(uid, "", nil)
	tokT1 := h.firebaseToken(uid, t1, nil)
	tokUnlisted := h.firebaseToken(uid, tOther, nil)

	for name, tok := range map[string]string{
		"top-level tenant":  tokTopTenant,
		"top-level tid":     tokTopTenantID,
		"firebase.tenantId": tokNestedTenantID,
	} {
		if _, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, reqAuth, tok, nil, ""); !errors.Is(err, caller.ErrUnauthenticated) {
			t.Errorf("%s with -require-firebase-tenant: err=%v, want ErrUnauthenticated", name, err)
		}
		if p, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, listedAuth, tok, nil, ""); err != nil || p.ID != uid {
			t.Errorf("%s without require: p=%+v err=%v, want project id %q", name, p, err, uid)
		}
	}
	if _, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, listedAuth, tokUnlistedPlusTop, nil, ""); !errors.Is(err, caller.ErrUnauthenticated) {
		t.Errorf("unlisted firebase.tenant with listed top-level tenant: err=%v, want ErrUnauthenticated", err)
	}
	if p, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, listedAuth, tokT1PlusTopT2, nil, ""); err != nil || p.ID != t1+"."+uid {
		t.Errorf("t1 with top-level t2: p=%+v err=%v, want %q", p, err, t1+"."+uid)
	}

	// Request headers and query parameters cannot name or override a tenant.
	spoofHeaders := map[string]string{
		"X-Firebase-Tenant":          t1,
		"X-Tenant":                   t1,
		"X-Identity-Platform-Tenant": t1,
	}
	if _, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, reqAuth, tokProj, spoofHeaders, "tenant="+t1); !errors.Is(err, caller.ErrUnauthenticated) {
		t.Errorf("project token with spoofed tenant header/query and require: err=%v", err)
	}
	if p, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, listedAuth, tokProj, spoofHeaders, "tenant="+t1); err != nil || p.ID != uid {
		t.Errorf("project token with spoofed tenant header/query: p=%+v err=%v, want %q", p, err, uid)
	}
	if _, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, listedAuth, tokUnlisted, spoofHeaders, "tenant="+t1); !errors.Is(err, caller.ErrUnauthenticated) {
		t.Errorf("unlisted token with spoofed listed header/query: err=%v", err)
	}
	spoofT2 := map[string]string{"X-Firebase-Tenant": t2, "X-Tenant": t2}
	if p, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, listedAuth, tokT1, spoofT2, "tenant="+t2); err != nil || p.ID != t1+"."+uid {
		t.Errorf("t1 token with spoofed t2 header/query: p=%+v err=%v, want %q", p, err, t1+"."+uid)
	}

	// Non-string firebase.tenant values are refused.
	for name, badVal := range map[string]any{
		"number": 42,
		"bool":   true,
		"array":  []string{t1},
		"object": map[string]any{"id": t1},
	} {
		tok := h.firebaseToken(uid, "", map[string]any{
			"firebase": map[string]any{"sign_in_provider": "google.com", "tenant": badVal},
		})
		if _, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, listedAuth, tok, nil, ""); !errors.Is(err, caller.ErrUnauthenticated) {
			t.Errorf("non-string firebase.tenant (%s): err=%v, want ErrUnauthenticated", name, err)
		}
	}

	// Part B: Invalid sub is still refused for a listed tenant.
	for name, over := range map[string]map[string]any{
		"empty sub": {"sub": ""},
		"long sub":  {"sub": strings.Repeat("a", 129)},
	} {
		tok := h.firebaseToken(uid, t1, over)
		if _, err := listedVer.Verify(t.Context(), tok); !errors.Is(err, authn.ErrInvalid) {
			t.Errorf("listed tenant %s: err=%v, want ErrInvalid", name, err)
		}
	}

	// Part C: Signature, project (aud), issuer (iss) and times (exp, nbf, iat,
	// auth_time) are checked BEFORE firebase.tenant is looked at. A defect in
	// any of them produces the exact same error whether the token carries a
	// listed tenant, an unlisted tenant or no tenant.
	now := time.Now()
	sign := func(mode, tenant string, over map[string]any) string {
		claims := h.firebaseClaims(uid, tenant, over)
		switch mode {
		case "bad-sig":
			return letPeopleInFromAFirebaseTenantSignRS256(t, h.keys.rsaOther, "fb-k1", claims)
		case "es256":
			return letPeopleInFromAFirebaseTenantSignES256(t, h.keys.ec, "ec-k1", claims)
		case "unknown-kid":
			return letPeopleInFromAFirebaseTenantSignRS256(t, h.keys.rsaGood, "fb-unknown", claims)
		default:
			return letPeopleInFromAFirebaseTenantSignRS256(t, h.keys.rsaGood, "fb-k1", claims)
		}
	}

	orderCases := []struct {
		name string
		mode string
		over map[string]any
	}{
		{"bad signature", "bad-sig", nil},
		{"wrong alg ES256", "es256", nil},
		{"unknown kid", "unknown-kid", nil},
		{"wrong project aud", "rs256", map[string]any{"aud": otherProj}},
		{"wrong issuer", "rs256", map[string]any{"iss": authn.FirebaseIssuer(otherProj)}},
		{"expired", "rs256", map[string]any{"exp": now.Add(-5 * time.Minute).Unix()}},
		{"nbf in future", "rs256", map[string]any{"nbf": now.Add(5 * time.Minute).Unix()}},
		{"iat in future", "rs256", map[string]any{"iat": now.Add(5 * time.Minute).Unix()}},
		{"missing iat", "rs256", map[string]any{"iat": nil}},
		{"auth_time in future", "rs256", map[string]any{"auth_time": now.Add(5 * time.Minute).Unix()}},
		{"missing auth_time", "rs256", map[string]any{"auth_time": nil}},
	}

	// Sanity check: valid token for t1 succeeds on both verifiers.
	if _, err := listedVer.Verify(t.Context(), tokT1); err != nil {
		t.Fatalf("sanity check listedVer(t1): %v", err)
	}
	if _, err := reqVer.Verify(t.Context(), tokT1); err != nil {
		t.Fatalf("sanity check reqVer(t1): %v", err)
	}

	for vName, ver := range map[string]caller.TokenVerifier{"listed": listedVer, "require": reqVer} {
		for _, tc := range orderCases {
			_, errListed := ver.Verify(t.Context(), sign(tc.mode, t1, tc.over))
			_, errUnlisted := ver.Verify(t.Context(), sign(tc.mode, tOther, tc.over))
			_, errProject := ver.Verify(t.Context(), sign(tc.mode, "", tc.over))
			for label, err := range map[string]error{"listed": errListed, "unlisted": errUnlisted, "project": errProject} {
				if !errors.Is(err, authn.ErrInvalid) {
					t.Errorf("%s/%s (%s): err=%v, want ErrInvalid", vName, tc.name, label, err)
				}
			}
			if errListed == nil || errUnlisted == nil || errProject == nil {
				continue
			}
			if errListed.Error() != errUnlisted.Error() || errListed.Error() != errProject.Error() {
				t.Errorf("%s/%s: tenant looked at before pre-checks: listed=%q unlisted=%q project=%q",
					vName, tc.name, errListed.Error(), errUnlisted.Error(), errProject.Error())
			}
			if strings.Contains(strings.ToLower(errUnlisted.Error()), "tenant") || strings.Contains(errUnlisted.Error(), tOther) {
				t.Errorf("%s/%s: error leaked tenant check before pre-checks: %q", vName, tc.name, errUnlisted.Error())
			}
		}
	}
}

// TestLetPeopleInFromAFirebaseTenantIdentityAndLinks checks that two tenants
// and the project itself with the same Firebase uid are distinct people
// (tenant.UID) in events, live roles, disabled state and sign-out, that Auth
// API links for the project's users never count for tenant users, and that a
// project user whose Flyerbase id would read like a listed tenant's person is
// refused.
func TestLetPeopleInFromAFirebaseTenantIdentityAndLinks(t *testing.T) {
	fbProj := "proj-" + letPeopleInFromAFirebaseTenantRandWord(6)
	h := letPeopleInFromAFirebaseTenantNewHarness(t, fbProj)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	t1 := "shop-" + letPeopleInFromAFirebaseTenantRandWord(5)
	t2 := "depot-" + letPeopleInFromAFirebaseTenantRandWord(5)
	tOther := "unlisted-" + letPeopleInFromAFirebaseTenantRandWord(5)
	sharedUID := "shared-" + letPeopleInFromAFirebaseTenantRandWord(5)
	uid2 := "second-" + letPeopleInFromAFirebaseTenantRandWord(5)
	uid3 := "third-" + letPeopleInFromAFirebaseTenantRandWord(5)
	linkedUID := "fb-linked-" + letPeopleInFromAFirebaseTenantRandWord(5)
	decoyLinkedUID := "fb-decoy-" + letPeopleInFromAFirebaseTenantRandWord(5)
	plainSub := "plain-" + letPeopleInFromAFirebaseTenantRandWord(5)
	admin := event.Origin{Source: "//test/admin", AuthType: event.AuthSystem, AuthID: "test"}

	fbIss := authn.FirebaseIssuer(fbProj)
	// Link project user sharedUID -> linkedUID, and also link subject "t1.sharedUID" -> decoyLinkedUID.
	if err := h.dir.Create(ctx, &auth.User{
		UID:       linkedUID,
		Roles:     []string{"project-role"},
		Providers: []auth.ProviderLink{{Issuer: fbIss, Subject: sharedUID}},
		CreatedAt: time.Now().UTC(),
	}, admin); err != nil {
		t.Fatal(err)
	}
	if err := h.dir.Create(ctx, &auth.User{
		UID:       decoyLinkedUID,
		Providers: []auth.ProviderLink{{Issuer: fbIss, Subject: t1 + "." + sharedUID}},
		CreatedAt: time.Now().UTC(),
	}, admin); err != nil {
		t.Fatal(err)
	}
	// Link a plain project subject to an id that reads like t1's user (distinct from uid2).
	if err := h.dir.Create(ctx, &auth.User{
		UID:       t1 + "." + uid3,
		Providers: []auth.ProviderLink{{Issuer: fbIss, Subject: plainSub}},
		CreatedAt: time.Now().UTC(),
	}, admin); err != nil {
		t.Fatal(err)
	}

	// Create distinct live directory records for t1.sharedUID, t2.sharedUID, and project uid2.
	if err := h.dir.Create(ctx, &auth.User{
		UID:       t1 + "." + sharedUID,
		Roles:     []string{"editor"},
		CreatedAt: time.Now().UTC(),
	}, admin); err != nil {
		t.Fatal(err)
	}
	if err := h.dir.Create(ctx, &auth.User{
		UID:       t2 + "." + sharedUID,
		Roles:     []string{"viewer"},
		CreatedAt: time.Now().UTC(),
	}, admin); err != nil {
		t.Fatal(err)
	}
	if err := h.dir.Create(ctx, &auth.User{
		UID:       uid2,
		Roles:     []string{"admin"},
		CreatedAt: time.Now().UTC(),
	}, admin); err != nil {
		t.Fatal(err)
	}

	live := liveauth.Start(ctx, h.js, h.project, h.env, 5*time.Second)
	letPeopleInFromAFirebaseTenantWaitLive(t, live, linkedUID, func(u caller.LiveUser, ok bool) bool {
		return ok && slices.Equal(u.Roles, []string{"project-role"})
	}, "project-role")
	letPeopleInFromAFirebaseTenantWaitLive(t, live, t1+"."+sharedUID, func(u caller.LiveUser, ok bool) bool {
		return ok && slices.Equal(u.Roles, []string{"editor"})
	}, "editor role")
	letPeopleInFromAFirebaseTenantWaitLive(t, live, t2+"."+sharedUID, func(u caller.LiveUser, ok bool) bool {
		return ok && slices.Equal(u.Roles, []string{"viewer"})
	}, "viewer role")
	letPeopleInFromAFirebaseTenantWaitLive(t, live, uid2, func(u caller.LiveUser, ok bool) bool {
		return ok && slices.Equal(u.Roles, []string{"admin"})
	}, "admin role")

	a, ver := h.authWith(false, live, "-firebase-tenants="+t1+","+t2)

	// Part A: Links for project users never count for tenant users, while project users still use them.
	tokT1Shared := h.firebaseToken(sharedUID, t1, map[string]any{"roles": []string{"token-only"}})
	tokT2Shared := h.firebaseToken(sharedUID, t2, map[string]any{"roles": []string{"token-only"}})
	tokProjShared := h.firebaseToken(sharedUID, "", nil)

	pProj, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, a, tokProjShared, nil, "")
	if err != nil || pProj.ID != linkedUID || pProj.UID != sharedUID || !slices.Equal(pProj.Roles, []string{"project-role"}) {
		t.Fatalf("linked project user: p=%+v err=%v", pProj, err)
	}
	pT1, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, a, tokT1Shared, nil, "")
	if err != nil || pT1.ID != t1+"."+sharedUID || pT1.UID != sharedUID || !slices.Equal(pT1.Roles, []string{"editor"}) {
		t.Fatalf("tenant t1 user with linked project namesake: p=%+v err=%v", pT1, err)
	}
	pT2, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, a, tokT2Shared, nil, "")
	if err != nil || pT2.ID != t2+"."+sharedUID || pT2.UID != sharedUID || !slices.Equal(pT2.Roles, []string{"viewer"}) {
		t.Fatalf("tenant t2 user with linked project namesake: p=%+v err=%v", pT2, err)
	}

	// Unlinking the project's sharedUID refuses the project token, not the tenant tokens.
	if err := h.dir.Unlink(ctx, linkedUID, auth.ProviderLink{Issuer: fbIss, Subject: sharedUID}, admin); err != nil {
		t.Fatal(err)
	}
	freshAfterUnlink, _ := h.authWith(false, live, "-firebase-tenants="+t1+","+t2)
	if _, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, freshAfterUnlink, tokProjShared, nil, ""); !errors.Is(err, caller.ErrUnauthenticated) {
		t.Fatalf("unlinked project user: err=%v, want ErrUnauthenticated", err)
	}
	if p, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, freshAfterUnlink, tokT1Shared, nil, ""); err != nil || p.ID != t1+"."+sharedUID {
		t.Fatalf("tenant t1 after project unlink: p=%+v err=%v", p, err)
	}

	// Part B: Live roles, disabled and sign-out are isolated per tenant.UID.
	tokT1U2 := h.firebaseToken(uid2, t1, map[string]any{"roles": []string{"member"}})
	tokProjU2 := h.firebaseToken(uid2, "", map[string]any{"roles": []string{"guest"}})
	if p, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, a, tokT1U2, nil, ""); err != nil || p.ID != t1+"."+uid2 || !slices.Equal(p.Roles, []string{"member"}) {
		t.Fatalf("t1 uid2 must not inherit project uid2 live roles: p=%+v err=%v", p, err)
	}
	if p, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, a, tokProjU2, nil, ""); err != nil || p.ID != uid2 || !slices.Equal(p.Roles, []string{"admin"}) {
		t.Fatalf("project uid2 live roles: p=%+v err=%v", p, err)
	}

	// Disable t1.sharedUID: t1 refused, t2 and project unaffected.
	if _, err := h.dir.SetDisabled(ctx, t1+"."+sharedUID, true, admin); err != nil {
		t.Fatal(err)
	}
	letPeopleInFromAFirebaseTenantWaitLive(t, live, t1+"."+sharedUID, func(u caller.LiveUser, ok bool) bool {
		return ok && u.Disabled
	}, "disabled")
	if _, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, a, tokT1Shared, nil, ""); !errors.Is(err, caller.ErrDisabled) {
		t.Fatalf("disabled t1 user: err=%v, want ErrDisabled", err)
	}
	if p, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, a, tokT2Shared, nil, ""); err != nil || p.ID != t2+"."+sharedUID {
		t.Fatalf("t2 user after t1 disabled: p=%+v err=%v", p, err)
	}

	// Disable project uid2: project refused, t1 uid2 unaffected.
	if _, err := h.dir.SetDisabled(ctx, uid2, true, admin); err != nil {
		t.Fatal(err)
	}
	letPeopleInFromAFirebaseTenantWaitLive(t, live, uid2, func(u caller.LiveUser, ok bool) bool {
		return ok && u.Disabled
	}, "project uid2 disabled")
	if _, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, a, tokProjU2, nil, ""); !errors.Is(err, caller.ErrDisabled) {
		t.Fatalf("disabled project uid2: err=%v, want ErrDisabled", err)
	}
	if p, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, a, tokT1U2, nil, ""); err != nil || p.ID != t1+"."+uid2 {
		t.Fatalf("t1 uid2 after project uid2 disabled: p=%+v err=%v", p, err)
	}

	// Sign out t2.sharedUID everywhere: old token refused, new auth_time accepted.
	if _, err := h.dir.SignOut(ctx, t2+"."+sharedUID, time.Now, admin); err != nil {
		t.Fatal(err)
	}
	letPeopleInFromAFirebaseTenantWaitLive(t, live, t2+"."+sharedUID, func(u caller.LiveUser, ok bool) bool {
		return ok && !u.ValidSince.IsZero()
	}, "signed out")
	if _, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, a, tokT2Shared, nil, ""); !errors.Is(err, caller.ErrSignedOut) {
		t.Fatalf("signed-out t2 user: err=%v, want ErrSignedOut", err)
	}
	tokT2Fresh := h.firebaseToken(sharedUID, t2, map[string]any{"auth_time": time.Now().Add(2 * time.Second).Unix()})
	if p, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, a, tokT2Fresh, nil, ""); err != nil || p.ID != t2+"."+sharedUID {
		t.Fatalf("fresh t2 sign-in after sign-out: p=%+v err=%v", p, err)
	}

	// Re-enable t1.sharedUID so we can test events below.
	if _, err := h.dir.SetDisabled(ctx, t1+"."+sharedUID, false, admin); err != nil {
		t.Fatal(err)
	}
	letPeopleInFromAFirebaseTenantWaitLive(t, live, t1+"."+sharedUID, func(u caller.LiveUser, ok bool) bool {
		return ok && !u.Disabled
	}, "re-enabled")

	// Part C: Collision refusal for project users whose own id reads like a
	// listed tenant's person (both unlinked and resolved through a link).
	unlinkedUID := "free-" + letPeopleInFromAFirebaseTenantRandWord(5)
	freshColl, _ := h.authWith(false, nil, "-firebase-tenants="+t1+","+t2)
	for name, badTok := range map[string]string{
		"unlinked t1 prefix": h.firebaseToken(t1+"."+unlinkedUID, "", nil),
		"unlinked t2 prefix": h.firebaseToken(t2+"."+unlinkedUID, "", nil),
		"linked to t1 uid":   h.firebaseToken(plainSub, "", nil),
	} {
		if _, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, freshColl, badTok, nil, ""); !errors.Is(err, caller.ErrUnauthenticated) {
			t.Errorf("colliding project user (%s): err=%v, want ErrUnauthenticated", name, err)
		}
	}
	// Non-colliding project ids, dotted tenant uids, and Flyerbase's own tokens still work.
	for name, tc := range map[string]struct {
		tok    string
		wantID string
	}{
		"exact tenant name without dot": {h.firebaseToken(t1, "", nil), t1},
		"similar prefix before dot":     {h.firebaseToken(t1+"x."+unlinkedUID, "", nil), t1 + "x." + unlinkedUID},
		"unlisted tenant prefix":        {h.firebaseToken(tOther+"."+unlinkedUID, "", nil), tOther + "." + unlinkedUID},
		"tenant user with dot in uid":   {h.firebaseToken("part."+unlinkedUID, t1, nil), t1 + ".part." + unlinkedUID},
		"Flyerbase own token with dot":  {h.flyerbaseToken(t1+"."+unlinkedUID, nil), t1 + "." + unlinkedUID},
	} {
		p, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, freshColl, tc.tok, nil, "")
		if err != nil || p.ID != tc.wantID {
			t.Errorf("%s: p=%+v err=%v, want ID=%q", name, p, err, tc.wantID)
		}
	}

	// Part D: Real events in Data API, Messaging API and Config API carry tenant.UID.
	scope := subject.Scope{Project: h.project, Env: h.env, Database: "default"}
	log := &commitlog.Log{JS: h.js, Scope: scope}
	if err := log.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	rsDir := t.TempDir()
	const permitAllSchema = `entity User = { roles: Set<String>, emailVerified: Bool };
entity Guest;
entity Item;
type RequestContext = { now: datetime };
action create appliesTo { principal: [User, Guest], resource: [Item], context: RequestContext };
`
	const permitAllCedar = `permit (principal is User, action == Action::"create", resource is Item);`
	if err := os.WriteFile(filepath.Join(rsDir, "schema.cedarschema"), []byte(permitAllSchema), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rsDir, "allow.cedar"), []byte(permitAllCedar), 0o600); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(rsDir)
	if err != nil {
		t.Fatal(err)
	}
	dapi := &dataapi.API{
		Log:      log,
		Rules:    rules.New(rs),
		Types:    map[string]string{"items": "Item"},
		Source:   "//test/data",
		Verifier: ver,
		Live:     live,
	}
	handler := dapi.Handler()
	for _, tc := range []struct {
		doc    string
		tok    string
		wantID string
	}{
		{"items/d1", tokT1Shared, t1 + "." + sharedUID},
		{"items/d2", tokT2Fresh, t2 + "." + sharedUID},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/documents/"+tc.doc, bytes.NewBufferString(`{"ok":true}`))
		req.Header.Set("Authorization", "Bearer "+tc.tok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("POST %s: status %d body %s", tc.doc, rec.Code, rec.Body.String())
		}
		ev, _, found, err := log.Latest(ctx, tc.doc)
		if err != nil || !found {
			t.Fatalf("log.Latest(%s): found=%v err=%v", tc.doc, found, err)
		}
		if ev.AuthType != event.AuthUser || ev.AuthID != tc.wantID {
			t.Errorf("data event %s: auth=(%s, %q), want (%s, %q)", tc.doc, ev.AuthType, ev.AuthID, event.AuthUser, tc.wantID)
		}
	}

	// Messaging API: device registration event and ownership isolation.
	msgRS, err := rules.LoadDir("../messaging/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	me := messaging.Env{JS: h.js, Project: h.project, Env: h.env, Replicas: 1, Source: "//test/messaging"}
	if err := me.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	msgMux := http.NewServeMux()
	(&messaging.API{Env: me, Rules: rules.New(msgRS), Source: "//test/messaging", Verifier: ver, Live: live}).Register(msgMux)
	devTok := "dev-" + letPeopleInFromAFirebaseTenantRandWord(8)
	regReq := httptest.NewRequest(http.MethodPost, "/v1/messaging/devices", bytes.NewBufferString(`{"provider":"fcm","token":"`+devTok+`"}`))
	regReq.Header.Set("Authorization", "Bearer "+tokT1Shared)
	regRec := httptest.NewRecorder()
	msgMux.ServeHTTP(regRec, regReq)
	if regRec.Code != http.StatusCreated {
		t.Fatalf("messaging register t1: %d %s", regRec.Code, regRec.Body.String())
	}
	var regResp map[string]string
	if err := json.Unmarshal(regRec.Body.Bytes(), &regResp); err != nil || regResp["uid"] != t1+"."+sharedUID {
		t.Fatalf("messaging register body: %s (%v)", regRec.Body.String(), err)
	}
	// Tenant t2 with the same Firebase uid cannot take over t1's device.
	takeReq := httptest.NewRequest(http.MethodPost, "/v1/messaging/devices", bytes.NewBufferString(`{"provider":"fcm","token":"`+devTok+`"}`))
	takeReq.Header.Set("Authorization", "Bearer "+tokT2Fresh)
	takeRec := httptest.NewRecorder()
	msgMux.ServeHTTP(takeRec, takeReq)
	if takeRec.Code != http.StatusForbidden {
		t.Fatalf("messaging takeover by t2 same uid: status %d, want 403", takeRec.Code)
	}

	// Config API: Apply + Rewrite stamps tenant.UID as targetingKey and flyerbase.uid.
	cfgAuth, _ := h.authWith(true, live, "-firebase-tenants="+t1+","+t2)
	cfgP, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, cfgAuth, tokT1Shared, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	rewritten, err := config.Rewrite([]byte(`{"context":{"targetingKey":"spoof"}}`), cfgP)
	if err != nil {
		t.Fatal(err)
	}
	var cfgBody struct {
		Context struct {
			TargetingKey string `json:"targetingKey"`
			Flyerbase    struct {
				UID   string   `json:"uid"`
				Roles []string `json:"roles"`
			} `json:"flyerbase"`
		} `json:"context"`
	}
	if err := json.Unmarshal(rewritten, &cfgBody); err != nil {
		t.Fatal(err)
	}
	if cfgBody.Context.TargetingKey != t1+"."+sharedUID || cfgBody.Context.Flyerbase.UID != t1+"."+sharedUID || !slices.Equal(cfgBody.Context.Flyerbase.Roles, []string{"editor"}) {
		t.Errorf("config rewrite = %s, want targetingKey & uid %q with live roles", rewritten, t1+"."+sharedUID)
	}
}

// TestLetPeopleInFromAFirebaseTenantRules checks that rules see what
// Firestore's see: request.auth.uid is the Firebase uid without the tenant
// prefix, and request.auth.token.firebase.tenant is the tenant.
func TestLetPeopleInFromAFirebaseTenantRules(t *testing.T) {
	fbProj := "proj-" + letPeopleInFromAFirebaseTenantRandWord(6)
	h := letPeopleInFromAFirebaseTenantNewHarness(t, fbProj)
	ctx := t.Context()

	t1 := "shop-" + letPeopleInFromAFirebaseTenantRandWord(5)
	t2 := "depot-" + letPeopleInFromAFirebaseTenantRandWord(5)
	uid := "u-" + letPeopleInFromAFirebaseTenantRandWord(6)
	uidProj := "p-" + letPeopleInFromAFirebaseTenantRandWord(6)

	const rulesSrc = `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /tenants/{tid}/profiles/{uid} {
      allow create, update: if request.auth != null
        && request.auth.token.firebase.tenant == tid
        && request.auth.uid == uid;
    }
    match /tenants/{tid}/notes/{id} {
      allow create, update: if request.auth != null
        && request.auth.token.firebase.tenant == tid
        && request.resource.data.owner == request.auth.uid;
    }
    match /byuid/{uid} {
      allow create, update: if request.auth != null
        && request.auth.uid == uid;
    }
  }
}
`
	tr, err := firestore.Translate(rulesSrc, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("firestore.Translate: %v", err)
	}
	dir := t.TempDir()
	if err := tr.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}

	scope := subject.Scope{Project: h.project, Env: h.env, Database: "default"}
	log := &commitlog.Log{JS: h.js, Scope: scope}
	if err := log.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	_, ver := h.authWith(false, nil, "-firebase-tenants="+t1+","+t2)
	api := &dataapi.API{
		Log:       log,
		Rules:     rules.New(rs),
		Firestore: manifest,
		Source:    "//test/rules",
		Verifier:  ver,
	}
	handler := api.Handler()

	tokT1 := h.firebaseToken(uid, t1, nil)
	tokT2 := h.firebaseToken(uid, t2, nil)
	tokProj := h.firebaseToken(uid, "", nil)
	tokProjOther := h.firebaseToken(uidProj, "", nil)

	put := func(tok, docPath, body string) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/v1/documents/"+docPath, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}

	for _, tc := range []struct {
		name string
		tok  string
		doc  string
		body string
		want int
	}{
		{"t1 own profile by Firebase uid", tokT1, "tenants/" + t1 + "/profiles/" + uid, `{"a":1}`, http.StatusOK},
		{"t1 profile using prefixed id denied", tokT1, "tenants/" + t1 + "/profiles/" + t1 + "." + uid, `{"a":1}`, http.StatusForbidden},
		{"t1 cross-tenant profile denied", tokT1, "tenants/" + t2 + "/profiles/" + uid, `{"a":1}`, http.StatusForbidden},
		{"t1 note with Firebase uid owner", tokT1, "tenants/" + t1 + "/notes/n1", `{"owner":"` + uid + `"}`, http.StatusOK},
		{"t1 note with prefixed owner denied", tokT1, "tenants/" + t1 + "/notes/n2", `{"owner":"` + t1 + "." + uid + `"}`, http.StatusForbidden},
		{"t1 cross-tenant note denied", tokT1, "tenants/" + t2 + "/notes/n3", `{"owner":"` + uid + `"}`, http.StatusForbidden},
		{"t2 own profile by same Firebase uid", tokT2, "tenants/" + t2 + "/profiles/" + uid, `{"a":2}`, http.StatusOK},
		{"t2 cross-tenant profile denied", tokT2, "tenants/" + t1 + "/profiles/" + uid, `{"a":2}`, http.StatusForbidden},
		{"project user with same uid denied by tenant rule", tokProj, "tenants/" + t1 + "/profiles/" + uid, `{"a":3}`, http.StatusForbidden},
		{"project user with own uid denied by tenant rule", tokProjOther, "tenants/" + t1 + "/profiles/" + uidProj, `{"a":3}`, http.StatusForbidden},
		{"uid-only rule sees raw Firebase uid for t1", tokT1, "byuid/" + uid, `{"a":4}`, http.StatusOK},
		{"uid-only rule sees raw Firebase uid for t2", tokT2, "byuid/" + uid, `{"a":5}`, http.StatusOK},
		{"uid-only rule sees raw Firebase uid for project", tokProjOther, "byuid/" + uidProj, `{"a":6}`, http.StatusOK},
	} {
		if got := put(tc.tok, tc.doc, tc.body); got != tc.want {
			t.Errorf("%s (%s): status %d, want %d", tc.name, tc.doc, got, tc.want)
		}
	}

	// Commit log events still record tenant.UID even though rules saw the raw Firebase uid.
	for _, tc := range []struct {
		doc    string
		wantID string
	}{
		{"tenants/" + t1 + "/profiles/" + uid, t1 + "." + uid},
		{"tenants/" + t2 + "/profiles/" + uid, t2 + "." + uid},
	} {
		ev, _, found, err := log.Latest(ctx, tc.doc)
		if err != nil || !found || ev.AuthID != tc.wantID {
			t.Errorf("event %s: found=%v authID=%q err=%v, want %q", tc.doc, found, ev.AuthID, err, tc.wantID)
		}
	}
}

// TestLetPeopleInFromAFirebaseTenantDocs checks that docs/auth-api.md explains
// how to configure Firebase tenants and warns that rules have to check the
// tenant themselves, as with Firestore.
func TestLetPeopleInFromAFirebaseTenantDocs(t *testing.T) {
	raw, err := os.ReadFile("../../docs/auth-api.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	const heading = "### Calling services with Firebase ID tokens"
	_, rest, ok := strings.Cut(doc, heading)
	if !ok {
		t.Fatalf("docs/auth-api.md missing section %q", heading)
	}
	// Stop at the next level-2 or level-3 heading (keep level-4 subheadings).
	section := rest
	for i := 0; i < len(rest); i++ {
		if rest[i] == '\n' && (strings.HasPrefix(rest[i+1:], "## ") || strings.HasPrefix(rest[i+1:], "### ")) {
			section = rest[:i]
			break
		}
	}
	lower := strings.ToLower(section)
	if strings.Contains(lower, "refused for now") {
		t.Error("docs/auth-api.md still says multi-tenant tokens are refused for now")
	}
	if !strings.Contains(section, "-firebase-tenants") {
		t.Error("docs/auth-api.md does not document -firebase-tenants")
	}
	if !strings.Contains(section, "-require-firebase-tenant") {
		t.Error("docs/auth-api.md does not document -require-firebase-tenant")
	}
	if !strings.Contains(section, "firebase.tenant") {
		t.Error("docs/auth-api.md does not mention firebase.tenant for rules")
	}
	rulesWarned := false
	for _, para := range strings.Split(section, "\n\n") {
		lp := strings.ToLower(para)
		if strings.Contains(lp, "rule") && strings.Contains(lp, "tenant") {
			rulesWarned = true
			break
		}
	}
	if !rulesWarned {
		t.Error("docs/auth-api.md does not explain that rules must check the tenant themselves")
	}
}

// TestLetPeopleInFromAFirebaseTenantDemo shows a service authenticating
// Firebase ID tokens from listed tenants, unlisted tenants and the project.
func TestLetPeopleInFromAFirebaseTenantDemo(t *testing.T) {
	h := letPeopleInFromAFirebaseTenantNewHarness(t, "acme-app")

	tokShop := h.firebaseToken("alice", "shop-a1b2c", nil)
	tokDepot := h.firebaseToken("alice", "depot-d3e4f", nil)
	tokOther := h.firebaseToken("alice", "other-9z8y7", nil)
	tokProj := h.firebaseToken("alice", "", nil)
	tokCollide := h.firebaseToken("shop-a1b2c.alice", "", nil)

	show := func(a caller.Authenticator, label, tok string) string {
		p, err := letPeopleInFromAFirebaseTenantCallPrincipal(t, a, tok, nil, "")
		if err != nil {
			line := fmt.Sprintf("  %-34s -> 401 refused", label)
			fmt.Println(line)
			return "401"
		}
		tenant := ""
		if fb, ok := p.Token["firebase"].(map[string]any); ok {
			tenant, _ = fb["tenant"].(string)
		}
		line := fmt.Sprintf("  %-34s -> 200 id=%s rules.uid=%s rules.tenant=%s", label, p.ID, p.UID, tenant)
		fmt.Println(line)
		return fmt.Sprintf("200 %s %s %s", p.ID, p.UID, tenant)
	}

	fmt.Println("Without -firebase-tenants:")
	plain, _ := h.authWith(false, nil)
	gotPlain := show(plain, "tenant shop-a1b2c, uid alice", tokShop)

	fmt.Println("With -firebase-tenants=shop-a1b2c,depot-d3e4f:")
	fs := flag.NewFlagSet("svc", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	f := auth.RegisterFirebaseFlags(fs)
	if err := fs.Parse([]string{
		"-firebase-project=acme-app",
		"-firebase-jwks=" + h.fbJWKS.URL,
		"-firebase-tenants=shop-a1b2c,depot-d3e4f",
	}); err != nil {
		fmt.Printf("  start failed: %v\n", err)
		t.Fatalf("parse -firebase-tenants: %v", err)
	}
	if err := f.Check(h.issuer); err != nil {
		fmt.Printf("  start failed: %v\n", err)
		t.Fatalf("check -firebase-tenants: %v", err)
	}
	listed := caller.Authenticator{Verifier: f.Verifier(h.js, h.project, h.env, h.fbVerifier)}
	applied, _ := h.authWith(true, nil, "-firebase-tenants=shop-a1b2c,depot-d3e4f")
	got := []string{
		gotPlain,
		show(listed, "tenant shop-a1b2c, uid alice", tokShop),
		show(listed, "tenant depot-d3e4f, uid alice", tokDepot),
		show(listed, "tenant other-9z8y7, uid alice", tokOther),
		show(listed, "project (no tenant), uid alice", tokProj),
		show(listed, "project uid shop-a1b2c.alice", tokCollide),
		show(listed, "project uid shop-a1b2c.alice.home", h.firebaseToken("shop-a1b2c.alice.home", "", nil)),
		show(applied, "Apply project uid shop-a1b2c.alice", tokCollide),
	}

	fmt.Println("With -require-firebase-tenant:")
	reqAuth, _ := h.authWith(false, nil, "-firebase-tenants=shop-a1b2c,depot-d3e4f", "-require-firebase-tenant")
	got = append(got,
		show(reqAuth, "project (no tenant), uid alice", tokProj),
		show(reqAuth, "tenant shop-a1b2c, uid alice", tokShop),
	)

	want := []string{
		"401",
		"200 shop-a1b2c.alice alice shop-a1b2c",
		"200 depot-d3e4f.alice alice depot-d3e4f",
		"401",
		"200 alice alice ",
		"401", "401",
		"401",
		"401",
		"200 shop-a1b2c.alice alice shop-a1b2c",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("demo outcomes = %v, want %v", got, want)
	}
}
