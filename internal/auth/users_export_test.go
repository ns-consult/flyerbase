package auth_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/event"
)

// The backup of an environment's users, from beginning to end: export them,
// lose them, import the file, and everybody signs in as who they were.
func TestExportWipeImportAndSignIn(t *testing.T) {
	e := setup(t)
	ctx, dir := t.Context(), e.svc.Dir
	by := event.Origin{Source: "//t", AuthType: event.AuthSystem}
	idp := func(sub, email, name string) string {
		return e.idp.token(t, sub, "flyerbase-app", map[string]any{"email": email, "email_verified": true, "name": name})
	}
	records := func() map[string]string {
		t.Helper()
		var b bytes.Buffer
		if _, err := dir.Export(ctx, &b); err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, l := range strings.Split(b.String(), "\n") {
			var r struct {
				UID string `json:"uid"`
			}
			if json.Unmarshal([]byte(l), &r) == nil && r.UID != "" {
				// The fields in one order, and numbers as they are written.
				record := map[string]any{}
				dec := json.NewDecoder(strings.NewReader(l))
				dec.UseNumber()
				if err := dec.Decode(&record); err != nil {
					t.Fatal(err)
				}
				b, _ := json.Marshal(record)
				out[r.UID] = string(b)
			}
		}
		return out
	}
	wipe := func() {
		t.Helper()
		if err := e.js.DeleteStream(ctx, dir.Stream()); err != nil {
			t.Fatal(err)
		}
		if err := dir.Ensure(ctx, 1); err != nil {
			t.Fatal(err)
		}
	}

	ana := e.signIn(200, idp("ana", "ana@example.com", "Ana"))
	e.call("/v1/accounts:link", 200, nil, ana.AccessToken, `{"idToken":"`+idp("ana-work", "ana@work.example", "Ana R.")+`"}`)
	// A number that a float can't hold.
	claims := map[string]any{"plan": "pro", "account": json.Number("9007199254740993")}
	if _, err := dir.SetClaims(ctx, ana.UID, []string{"editor", "admin"}, claims, by); err != nil {
		t.Fatal(err)
	}
	bo := e.signIn(200, idp("bo", "bo@example.com", "Bo"))
	if _, err := dir.SetDisabled(ctx, bo.UID, true, by); err != nil {
		t.Fatal(err)
	}
	cy := e.signIn(200, idp("cy", "cy@example.com", "Cy"))
	if _, err := dir.SignOut(ctx, cy.UID, time.Now, by); err != nil {
		t.Fatal(err)
	}
	anon := e.call("/v1/accounts:signInAnonymously", 200, nil, "", "")
	up := e.call("/v1/accounts:signInAnonymously", 200, nil, "", "")
	e.call("/v1/accounts:link", 200, nil, up.AccessToken, `{"idToken":"`+idp("di", "di@example.com", "Di")+`"}`)
	gone := e.signIn(200, idp("gone", "gone@example.com", "Gone"))
	if _, err := dir.EraseUser(ctx, gone.UID, by, 0); err != nil {
		t.Fatal(err)
	}

	var file bytes.Buffer
	n, err := dir.Export(ctx, &file)
	if err != nil || n != 5 || strings.Contains(file.String(), gone.UID) {
		t.Fatalf("exported %d, %v:\n%s", n, err, file.String())
	}
	before := records()
	if len(before) != 5 || !strings.Contains(before[ana.UID], `"account":9007199254740993`) {
		t.Fatalf("records: %v", before)
	}

	wipe()
	users, err := auth.ParseExport(bytes.NewReader(file.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if rep, err := dir.Import(ctx, users, true, nil, by); err != nil || len(rep.Created) != 5 || len(records()) != 0 {
		t.Fatalf("dry run: %+v, %v", rep, err)
	}
	rep, err := dir.Import(ctx, users, false, nil, by)
	if err != nil || len(rep.Created) != 5 || len(rep.Conflicts) != 0 {
		t.Fatalf("import: %+v, %v", rep, err)
	}
	after := records()
	for uid, was := range before {
		if after[uid] != was {
			t.Errorf("user %s\n was %s\n is  %s", uid, was, after[uid])
		}
	}
	if len(after) != len(before) {
		t.Errorf("%d users came back, want %d", len(after), len(before))
	}

	// Everybody is who they were, with each of their ways to sign in.
	for _, sub := range []string{"ana", "ana-work"} {
		in := e.signIn(200, e.idp.token(t, sub, "flyerbase-app", nil))
		if in.UID != ana.UID {
			t.Errorf("%s signs in as %s, want %s", sub, in.UID, ana.UID)
		}
		c, err := e.svc.Issuer.Verify(in.AccessToken)
		if err != nil || !slices.Equal(c.Roles, []string{"editor", "admin"}) || c.Custom["plan"] != "pro" {
			t.Errorf("%s has %+v (%v)", sub, c, err)
		}
	}
	e.signIn(403, idp("bo", "bo@example.com", "Bo"))
	e.call("/v1/token", 401, url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {cy.RefreshToken}}, "", "")
	if in := e.signIn(200, idp("cy", "cy@example.com", "Cy")); in.UID != cy.UID {
		t.Errorf("cy signs in as %s, want %s", in.UID, cy.UID)
	}
	if u, err := dir.Get(ctx, anon.UID); err != nil || !u.Anonymous {
		t.Errorf("the anonymous user is %+v, %v", u, err)
	}

	// Again: nothing changes. Into users who are here: as with any import, it
	// wins, but for the access with KeepAccess.
	if rep, err := dir.Import(ctx, users, false, nil, by); err != nil || rep.Unchanged != 5 {
		t.Errorf("again: %+v, %v", rep, err)
	}
	if _, err := dir.SetDisabled(ctx, bo.UID, false, by); err != nil {
		t.Fatal(err)
	}
	if rep, err := dir.ImportWith(ctx, users, auth.ImportOptions{KeepAccess: true}, nil, by); err != nil || rep.Unchanged != 5 {
		t.Errorf("keeping the access: %+v, %v", rep, err)
	}
	if rep, err := dir.Import(ctx, users, false, nil, by); err != nil || len(rep.Access) != 1 || rep.Access[0].UID != bo.UID {
		t.Errorf("not keeping it: %+v, %v", rep, err)
	}
}

// Everybody is in the file once however many they are, and people who sign in
// meanwhile aren't kept waiting.
func TestExportWhilePeopleSignIn(t *testing.T) {
	e := setup(t)
	ctx, dir := t.Context(), e.svc.Dir
	by := event.Origin{Source: "//t", AuthType: event.AuthSystem}
	users := make([]auth.ImportUser, 3000)
	for i := range users {
		users[i] = auth.ImportUser{UID: fmt.Sprintf("u%04d", i), Email: fmt.Sprintf("u%d@example.com", i)}
	}
	if _, err := dir.Import(ctx, users, false, nil, by); err != nil {
		t.Fatal(err)
	}
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		_, err := dir.Export(ctx, pw)
		_ = pw.CloseWithError(err)
		done <- err
	}()
	// The export has begun and waits for its reader.
	first := make([]byte, 1)
	if _, err := io.ReadFull(pr, first); err != nil {
		t.Fatal(err)
	}
	e.signIn(200, e.idp.token(t, "new", "flyerbase-app", nil))
	if _, err := dir.SetClaims(ctx, "u2999", []string{"late"}, nil, by); err != nil {
		t.Fatal(err)
	}
	if _, err := dir.EraseUser(ctx, "u2998", by, 0); err != nil {
		t.Fatal(err)
	}
	got, err := auth.ParseExport(io.MultiReader(bytes.NewReader(first), pr))
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, u := range got {
		if seen[u.UID] {
			t.Errorf("%s is there twice", u.UID)
		}
		seen[u.UID] = true
	}
	for i := range 2998 {
		if uid := fmt.Sprintf("u%04d", i); !seen[uid] {
			t.Fatalf("%s is missing", uid)
		}
	}
	if !seen["u2999"] {
		t.Error("u2999, who changed meanwhile, is missing")
	}
}

func TestParseExportRefusesWhatIsNotWhole(t *testing.T) {
	head := `{"flyerbaseUsers":1,"project":"acme","env":"dev","exportedAt":"2026-12-30T06:00:00Z"}` + "\n"
	a1 := `{"uid":"a","anonymous":false,"email":"a@one.example","createdAt":"2026-12-01T00:00:00Z"}` + "\n"
	a2 := strings.Replace(a1, "one", "two", 1)
	b := strings.Replace(a1, `"a"`, `"b"`, 1)
	noB := `{"uid":"b","deleted":true}` + "\n"
	end := func(n int) string { return fmt.Sprintf(`{"end":true,"lines":%d}`+"\n", n) }

	users, err := auth.ParseExport(strings.NewReader(head + a1 + b + a2 + noB + end(4)))
	if err != nil || len(users) != 1 || users[0].Email != "a@two.example" {
		t.Fatalf("the last line about somebody counts: %+v, %v", users, err)
	}
	for name, c := range map[string][2]string{
		"no end":           {head + a1, "ends too early"},
		"half a line":      {head + a1[:20], "ends too early"},
		"half an end":      {head + a1 + strings.TrimSpace(end(1)), "ends too early"},
		"a line is gone":   {head + a1 + end(2), "has 1 lines"},
		"another format":   {strings.Replace(head, ":1,", ":2,", 1) + a1 + end(1), "format 2"},
		"an unknown field": {head + strings.Replace(a1, `"anonymous"`, `"shape":1,"anonymous"`, 1) + end(1), "shape"},
		"nobody's record":  {head + `{"anonymous":false}` + "\n" + end(1), "no id"},
	} {
		if _, err := auth.ParseExport(strings.NewReader(c[0])); err == nil || !strings.Contains(err.Error(), c[1]) {
			t.Errorf("%s: %v, want %q", name, err, c[1])
		}
	}
}
