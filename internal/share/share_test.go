package share

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const example = `{"shares": [{
  "name": "catalog-for-storefront",
  "collection": "products",
  "to": [{"project": "storefront", "env": "prod", "issuer": "https://auth.example"}],
  "principals": ["user", "workload"],
  "type": "Product",
  "when": "resource.published == true",
  "expires": "2027-06-30T00:00:00Z"
}, {
  "name": "reviews",
  "collection": "reviews",
  "to": [{"project": "storefront", "env": "prod", "issuer": "https://auth.example"},
         {"project": "partner", "env": "prod", "issuer": "https://auth.partner.example", "audience": "partner-api"}]
}]}`

func TestParseAndCover(t *testing.T) {
	s, err := Parse([]byte(example))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		project, env, kind, coll string
		at                       time.Time
		want                     string
	}{
		{"storefront", "prod", "user", "products", now, "catalog-for-storefront"},
		{"storefront", "prod", "workload", "products", now, "catalog-for-storefront"},
		{"storefront", "prod", "agent", "products", now, ""},                                         // kind not listed
		{"storefront", "prod", "anonymous", "products", now, ""},                                     // kind not listed
		{"storefront", "staging", "user", "products", now, ""},                                       // other env
		{"storefront", "prod", "user", "orders", now, ""},                                            // not shared
		{"storefront", "prod", "user", "products", time.Date(2027, 6, 30, 0, 0, 0, 0, time.UTC), ""}, // expired
		{"partner", "prod", "user", "reviews", now, "reviews"},
		{"partner", "prod", "workload", "reviews", now, ""}, // default is users only
		{"partner", "prod", "user", "products", now, ""},
	} {
		sh, ok := s.Covering(c.project, c.env, c.kind, c.coll, c.at)
		if got := map[bool]string{true: sh.Name}[ok]; got != c.want {
			t.Errorf("%s/%s %s on %s at %v: share %q, want %q", c.project, c.env, c.kind, c.coll, c.at, got, c.want)
		}
	}

	gs, err := s.Grantees()
	if err != nil || len(gs) != 2 {
		t.Fatalf("grantees = %+v, %v", gs, err)
	}
	if gs[0].Aud() != "fb-storefront-prod" || gs[1].Aud() != "partner-api" {
		t.Errorf("audiences %q %q", gs[0].Aud(), gs[1].Aud())
	}
}

func TestParseList(t *testing.T) {
	s, err := Parse([]byte(`[{"name": "a", "collection": "posts", "to": [{"project": "b", "env": "dev", "issuer": "http://auth:8080"}]}]`))
	if err != nil || len(s.Shares) != 1 {
		t.Fatalf("%+v %v", s, err)
	}
	if s, err := Parse([]byte(`[]`)); err != nil || len(s.Shares) != 0 {
		t.Fatalf("empty list: %+v %v", s, err)
	}
}

func TestParseRefuses(t *testing.T) {
	ok := `"to": [{"project": "b", "env": "dev", "issuer": "https://a"}]`
	for name, body := range map[string]string{
		"bad name":         `[{"name": "Bad_Name", "collection": "posts", ` + ok + `}]`,
		"duplicate":        `[{"name": "a", "collection": "posts", ` + ok + `}, {"name": "a", "collection": "x", ` + ok + `}]`,
		"subcollection":    `[{"name": "a", "collection": "posts/p1/comments", ` + ok + `}]`,
		"no grantee":       `[{"name": "a", "collection": "posts", "to": []}]`,
		"no issuer":        `[{"name": "a", "collection": "posts", "to": [{"project": "b", "env": "dev"}]}]`,
		"bad kind":         `[{"name": "a", "collection": "posts", "principals": ["admin"], ` + ok + `}]`,
		"ambiguous issuer": `[{"name": "a", "collection": "posts", "to": [{"project": "b", "env": "dev", "issuer": "https://a", "audience": "x"}, {"project": "c", "env": "dev", "issuer": "https://a", "audience": "x"}]}]`,
		"not json":         `shares: []`,
	} {
		if _, err := Parse([]byte(body)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
}

func TestLoad(t *testing.T) {
	if s, err := Load(""); err != nil || len(s.Shares) != 0 {
		t.Fatalf("no file: %+v %v", s, err)
	}
	p := filepath.Join(t.TempDir(), "shares.json")
	if err := os.WriteFile(p, []byte(example), 0o600); err != nil {
		t.Fatal(err)
	}
	if s, err := Load(p); err != nil || len(s.Shares) != 2 {
		t.Fatalf("%+v %v", s, err)
	}
	var nilSet *Set
	if _, ok := nilSet.Covering("b", "dev", "user", "posts", time.Now()); ok {
		t.Error("nil set covers nothing")
	}
}

func TestWhenNeedsType(t *testing.T) {
	ok := `"to": [{"project": "b", "env": "dev", "issuer": "https://a"}]`
	if _, err := Parse([]byte(`[{"name": "a", "collection": "posts", "when": "resource.x", ` + ok + `}]`)); !errors.Is(err, ErrInvalid) {
		t.Errorf("when without type: %v", err)
	}
	if _, err := Parse([]byte(`[{"name": "a", "collection": "posts", "type": "bad type", ` + ok + `}]`)); !errors.Is(err, ErrInvalid) {
		t.Errorf("bad type: %v", err)
	}
	if _, err := Parse([]byte(`[{"name": "a", "collection": "posts", "type": "Post", "when": "resource.x", ` + ok + `}]`)); err != nil {
		t.Error(err)
	}
}

func TestLiveWatch(t *testing.T) {
	p := filepath.Join(t.TempDir(), "shares.json")
	if err := os.WriteFile(p, []byte(example), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	l := NewLive(s)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	var logs []string
	go l.Watch(ctx, p, 5*time.Millisecond, func(f string, a ...any) {
		mu.Lock()
		defer mu.Unlock()
		logs = append(logs, fmt.Sprintf(f, a...))
	})
	wait := func(what string, cond func() bool) {
		t.Helper()
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if cond() {
				return
			}
		}
		t.Fatalf("timed out waiting for %s", what)
	}

	// A broken file keeps the current shares.
	if err := os.WriteFile(p, []byte(`[{"name": "BAD"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	wait("the bad file to be reported", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(logs) > 0 && strings.Contains(logs[len(logs)-1], "keeping the current shares")
	})
	if len(l.Load().Shares) != 2 {
		t.Fatal("a bad file replaced the shares")
	}
	// Removing a share revokes it.
	if err := os.WriteFile(p, []byte(`[]`), 0o600); err != nil {
		t.Fatal(err)
	}
	wait("the share to go", func() bool { return len(l.Load().Shares) == 0 })
	// So does removing the file.
	if err := os.WriteFile(p, []byte(example), 0o600); err != nil {
		t.Fatal(err)
	}
	wait("the shares to come back", func() bool { return len(l.Load().Shares) == 2 })
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	wait("the file's removal", func() bool { return len(l.Load().Shares) == 0 })

	var nilLive *Live
	if len(nilLive.Load().Shares) != 0 {
		t.Error("nil Live shares nothing")
	}
}
