package subject

import (
	"errors"
	"testing"
)

// The hash is part of the data format: these values must never change, or
// documents of a sharded database would be looked for on the wrong stream.
func TestShardOfIsStable(t *testing.T) {
	for _, c := range []struct {
		path string
		n, k int
	}{
		{"posts/p1", 1, 0},
		{"posts/p1", 8, goldenShard("posts/p1", 8)},
		{"users/alice", 16, goldenShard("users/alice", 16)},
	} {
		k, err := ShardOf(c.path, c.n)
		if err != nil || k != c.k {
			t.Errorf("ShardOf(%q, %d) = %d, %v; want %d", c.path, c.n, k, err, c.k)
		}
	}
	var got [3]int
	for i, path := range []string{"posts/p1", "users/alice", "orders/o-42"} {
		got[i], _ = ShardOf(path, 1024)
	}
	if got != pinnedShards {
		t.Errorf("shards of 1024 moved: %v, want %v", got, pinnedShards)
	}
}

// pinnedShards were checked against an independent FNV-1a 32 in Python.
var pinnedShards = [3]int{510, 772, 699}

func goldenShard(path string, n int) int {
	k, _ := ShardOf(path, 1024)
	return k & (n - 1)
}

func TestShardKeepsSubcollectionsTogether(t *testing.T) {
	top, _ := ShardOf("posts/p1", 64)
	for _, p := range []string{"posts/p1/comments/c1", "/posts/p1/comments/c2/likes/l1/", "posts/p1/x/y"} {
		if k, err := ShardOf(p, 64); err != nil || k != top {
			t.Errorf("%s in shard %d (%v), top-level document in %d", p, k, err, top)
		}
	}
}

func TestShardOfSpreads(t *testing.T) {
	const n = 8
	counts := make([]int, n)
	for i := range 8000 {
		k, err := ShardOf("posts/doc-"+itoa(i), n)
		if err != nil {
			t.Fatal(err)
		}
		counts[k]++
	}
	for k, c := range counts {
		if c < 800 || c > 1200 {
			t.Errorf("shard %d got %d of 8000 documents, want about 1000: %v", k, c, counts)
		}
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for ; i > 0; i /= 10 {
		b = append([]byte{byte('0' + i%10)}, b...)
	}
	return string(b)
}

func TestShardOfRejects(t *testing.T) {
	for _, c := range []struct {
		path string
		n    int
	}{{"posts/p1", 0}, {"posts/p1", 3}, {"posts/p1", 2048}, {"posts", 4}, {"", 4}} {
		if _, err := ShardOf(c.path, c.n); !errors.Is(err, ErrInvalid) {
			t.Errorf("ShardOf(%q, %d) = %v, want ErrInvalid", c.path, c.n, err)
		}
	}
}

func TestOneShardIsTodaysNames(t *testing.T) {
	s := Scope{"acme", "dev", "main-db"}
	sh, err := s.ShardFor("posts/p1/comments/c1", 1)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := s.Document("posts/p1/comments/c1")
	got, err := sh.Document("posts/p1/comments/c1")
	if err != nil || got != want || sh.Stream() != s.Stream() || sh.Prefix() != s.Prefix() || sh.ReadCheckPrefix() != s.ReadCheckPrefix() {
		t.Errorf("one shard: %s %v / %s %s %s", got, err, sh.Stream(), sh.Prefix(), sh.ReadCheckPrefix())
	}
}

func TestShardNamesAndRoundTrip(t *testing.T) {
	s := Scope{"acme", "dev", "main-db"}
	path := "posts/a b/comments/c1"
	sh, err := s.ShardFor(path, 4)
	if err != nil {
		t.Fatal(err)
	}
	subj, err := sh.Document(path)
	if err != nil {
		t.Fatal(err)
	}
	wantPrefix := "fb.acme.dev.db.main-db.shard." + itoa(sh.K) + ".doc"
	if sh.Prefix() != wantPrefix || sh.Stream() != "FB_ACME_DEV_DB_MAIN_DB_S"+itoa(sh.K) ||
		sh.ReadCheckPrefix() != "fb.acme.dev.db.main-db.shard."+itoa(sh.K)+".readcheck" {
		t.Errorf("names: %s %s %s", sh.Prefix(), sh.Stream(), sh.ReadCheckPrefix())
	}
	if !Matches(sh.Prefix()+".>", subj) {
		t.Errorf("%s not under %s", subj, sh.Prefix())
	}
	gs, k, gp, err := ParseShardDocument(subj)
	if err != nil || gs != s || k != sh.K || gp != path {
		t.Errorf("ParseShardDocument(%s) = %v %d %q %v", subj, gs, k, gp, err)
	}
	if gs, gp, err := ParseDocument(subj); err != nil || gs != s || gp != path {
		t.Errorf("ParseDocument(%s) = %v %q %v", subj, gs, gp, err)
	}
	other := (sh.K + 1) % 4
	if _, err := (Shard{Scope: s, K: other, N: 4}).Document(path); !errors.Is(err, ErrInvalid) {
		t.Errorf("document written to shard %d accepted", other)
	}
	if _, _, _, err := ParseShardDocument("fb.acme.dev.db.main-db.shard.x.doc.posts.p1"); !errors.Is(err, ErrInvalid) {
		t.Error("bad shard token accepted")
	}
	all, err := s.Shards(4)
	if err != nil || len(all) != 4 || all[3].K != 3 || all[3].N != 4 {
		t.Errorf("Shards(4) = %v %v", all, err)
	}
}

func TestShardDocumentPattern(t *testing.T) {
	s := Scope{"acme", "dev", "main-db"}
	f, err := Shard{Scope: s, K: 2, N: 4}.DocumentPattern("posts/{id}")
	if err != nil || f != "fb.acme.dev.db.main-db.shard.2.doc.posts.*" {
		t.Errorf("pattern %q %v", f, err)
	}
	if f, _ := (Shard{Scope: s}).DocumentPattern("posts/{id}"); f != "fb.acme.dev.db.main-db.doc.posts.*" {
		t.Errorf("unsharded pattern %q", f)
	}
}

func TestShardRebase(t *testing.T) {
	db := Scope{Project: "demo", Env: "dev", Database: "default"}
	f, err := db.DocumentPattern("posts/{id}")
	if err != nil {
		t.Fatal(err)
	}
	got, ok := Shard{Scope: db, K: 3, N: 4}.Rebase(f)
	if want := "fb.demo.dev.db.default.shard.3.doc.posts.*"; !ok || got != want {
		t.Errorf("Rebase = %q %v, want %q", got, ok, want)
	}
	for _, bad := range []string{"fb.demo.dev.db.default.readcheck.>", "fb.demo.dev.db.other.doc.posts.*", "fb.demo.dev.storage.x.>"} {
		if _, ok := (Shard{Scope: db, K: 0, N: 4}).Rebase(bad); ok {
			t.Errorf("Rebase(%q) accepted", bad)
		}
	}
	if s, ok := DocumentScope("demo", "dev", f); !ok || s != db {
		t.Errorf("DocumentScope(%q) = %v %v", f, s, ok)
	}
	for _, bad := range []string{"fb.demo.dev.db.default.readcheck.x", "fb.demo.prod.db.default.doc.posts.*", "fb.demo.dev.obj.b.>", "fb.demo.dev.db.default.doc"} {
		if _, ok := DocumentScope("demo", "dev", bad); ok {
			t.Errorf("DocumentScope(%q) accepted", bad)
		}
	}
}
