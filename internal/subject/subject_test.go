package subject

import (
	"errors"
	"testing"
)

var acme = Scope{Project: "acme", Env: "dev", Database: "default"}

func TestDocumentRoundTrip(t *testing.T) {
	for _, path := range []string{
		"posts/p1",
		"posts/p1/comments/c1",
		"users/alice@example.com",
		"weird/a.b*c>d e~f/sub/日本",
	} {
		subj, err := acme.Document(path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		scope, got, err := ParseDocument(subj)
		if err != nil || got != path || scope != acme {
			t.Fatalf("%s -> %s -> %v %q %v", path, subj, scope, got, err)
		}
	}
	subj, _ := acme.Document("users/alice@example.com")
	if subj != "fb.acme.dev.db.default.doc.users.alice~40example~2Ecom" {
		t.Fatal(subj)
	}
}

func TestDocumentRejects(t *testing.T) {
	for _, path := range []string{"posts", "posts/p1/comments", "/", "posts//x/y"} {
		if _, err := acme.Document(path); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%q: want ErrInvalid, got %v", path, err)
		}
	}
	if _, err := (Scope{"Acme", "dev", "default"}).Document("a/b"); !errors.Is(err, ErrInvalid) {
		t.Fatal("upper-case project accepted")
	}
}

func TestPatternsMatchLikePaths(t *testing.T) {
	cases := []struct {
		pattern, path string
		want          bool
	}{
		{"posts/{id}", "posts/p1", true},
		{"posts/{id}", "posts/p1/comments/c1", false},
		{"posts/{id}/comments/{cid}", "posts/p1/comments/c1", true},
		{"posts/{id}/comments/{cid}", "users/u1/comments/c1", false},
		{"posts/{rest=**}", "posts/p1/comments/c1", true},
		{"posts/{rest=**}", "users/u1", false},
		{"users/alice@example.com", "users/alice@example.com", true},
	}
	for _, c := range cases {
		f, err := acme.DocumentPattern(c.pattern)
		if err != nil {
			t.Fatal(err)
		}
		s, _ := acme.Document(c.path)
		if got := Matches(f, s); got != c.want {
			t.Errorf("%s on %s: got %v (filter %s, subject %s)", c.pattern, c.path, got, f, s)
		}
	}
	if _, err := acme.DocumentPattern("posts/{rest=**}/x"); !errors.Is(err, ErrInvalid) {
		t.Fatal("** in the middle accepted")
	}
}

func TestObjectAndOthers(t *testing.T) {
	s, err := Object("acme", "dev", "uploads", "flyers/jazz night.jpg")
	if err != nil || s != "fb.acme.dev.bucket.uploads.obj.flyers.jazz~20night~2Ejpg" {
		t.Fatal(s, err)
	}
	if !Matches("fb.acme.dev.bucket.uploads.obj.flyers.>", s) {
		t.Fatal("prefix filter should match")
	}
	if got := AuthLink("acme", "dev", "https://kc/realms/a", "u1"); got != "fb.acme.dev.auth.link.https~3A~2F~2Fkc~2Frealms~2Fa.u1" || !Matches(AuthFilter("acme", "dev"), got) {
		t.Fatal(got)
	}
	if AuthUser("acme", "dev", "u.1") != "fb.acme.dev.auth.user.u~2E1" {
		t.Fatal(AuthUser("acme", "dev", "u.1"))
	}
	if acme.Stream() != "FB_ACME_DEV_DB_DEFAULT" || EnvStream("my-app", "prod", "storage") != "FB_MY_APP_PROD_STORAGE" {
		t.Fatal(acme.Stream(), EnvStream("my-app", "prod", "storage"))
	}
	if Account("acme", "dev") != "fb-acme-dev" {
		t.Fatal()
	}
}

func FuzzEscape(f *testing.F) {
	f.Add("a.b*c>d e~f")
	f.Fuzz(func(t *testing.T, s string) {
		e := Escape(s)
		for i := 0; i < len(e); i++ {
			if c := e[i]; c == '.' || c == '*' || c == '>' || c == ' ' || c < 0x21 || c > 0x7e {
				t.Fatalf("token %q contains %q", e, c)
			}
		}
		if u, err := Unescape(e); err != nil || u != s {
			t.Fatalf("round trip %q -> %q -> %q %v", s, e, u, err)
		}
	})
}
