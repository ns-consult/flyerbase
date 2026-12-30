package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"

	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// The emulator takes rules that are imported again while it runs: with other
// paths, and with another document to look up.
func TestEmulatorTakesNewRules(t *testing.T) {
	importInto := func(dir, body string) {
		t.Helper()
		res, err := firestore.Translate("service cloud.firestore { match /databases/{db}/documents {\n"+body+"\n} }", firestore.DefaultOptions())
		if err != nil {
			t.Fatal(err)
		}
		if err := res.WriteDir(dir); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	importInto(dir, `match /pages/{id} { allow read: if true; }`)
	e := startOwnEmulator(t, newOwnFakePG(t), "-firestore-ruleset", dir)

	owner := ownAuthCtx(t.Context(), "owner")
	for path, who := range map[string]string{"pages/p": "x", "notes/n": "x", "teams/admins": "ada"} {
		_, err := e.c.Commit(owner, &pb.CommitRequest{Database: e.db, Writes: []*pb.Write{{Operation: &pb.Write_Update{
			Update: &pb.Document{Name: e.root + "/" + path, Fields: map[string]*pb.Value{"who": ownStrVal(who)}},
		}}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	get := func(uid, path string) codes.Code {
		ctx := ownAuthCtx(t.Context(), ownUnsignedJWT(t, map[string]any{"sub": uid, "user_id": uid}))
		_, err := e.c.GetDocument(ctx, &pb.GetDocumentRequest{Name: e.root + "/" + path})
		return status.Code(err)
	}
	wait := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s: not after 20 s", what)
			}
		}
	}
	if got := get("ada", "pages/p"); got != codes.OK {
		t.Fatalf("the first rules let everybody read pages: %v", got)
	}
	if got := get("ada", "notes/n"); got != codes.PermissionDenied {
		t.Fatalf("no match covers notes: %v", got)
	}

	importInto(dir, `match /notes/{id} { allow read: if get(/databases/$(db)/documents/teams/admins).data.who == request.auth.uid; }`)
	wait("ada may read notes and not pages", func() bool {
		return get("ada", "notes/n") == codes.OK && get("ada", "pages/p") == codes.PermissionDenied
	})
	if got := get("bob", "notes/n"); got != codes.PermissionDenied {
		t.Errorf("bob is no admin: %v", got)
	}

	// Rules that can't be read change nothing, and the next ones are taken.
	if err := os.WriteFile(filepath.Join(dir, "policies.cedar"), []byte("permit("), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(4 * rulesEvery)
	if a, b := get("ada", "notes/n"), get("bob", "notes/n"); a != codes.OK || b != codes.PermissionDenied {
		t.Errorf("after broken rules: ada %v, bob %v", a, b)
	}
	importInto(dir, `match /notes/{id} { allow read: if request.auth.uid == 'bob'; }`)
	wait("bob may read notes and ada not", func() bool {
		return get("bob", "notes/n") == codes.OK && get("ada", "notes/n") == codes.PermissionDenied
	})
}
