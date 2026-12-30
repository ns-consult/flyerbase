package subject

import (
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
)

// MaxShards bounds a database's shard count (ADR-0013).
const MaxShards = 1024

// ShardOf is the shard, in [0, n), of the document at path. The key is the
// top-level document, its first collection/id pair, so a document and all
// its subcollections share a shard and keep atomic batches. The hash is
// FNV-1a 32 of "collection/id" and must never change: changing it moves
// documents between streams. n must be a power of two in [1, MaxShards].
func ShardOf(path string, n int) (int, error) {
	if err := validShards(n); err != nil {
		return 0, err
	}
	segs := splitPath(path)
	if len(segs) < 2 || segs[0] == "" || segs[1] == "" {
		return 0, fmt.Errorf("%w: %q has no top-level document", ErrInvalid, path)
	}
	if n == 1 {
		return 0, nil
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(segs[0] + "/" + segs[1]))
	return int(h.Sum32() & uint32(n-1)), nil
}

func validShards(n int) error {
	if n < 1 || n > MaxShards || n&(n-1) != 0 {
		return fmt.Errorf("%w: shard count %d must be a power of two from 1 to %d", ErrInvalid, n, MaxShards)
	}
	return nil
}

// Shard is shard K of a database split into N shards. With N = 1 every
// name is exactly the unsharded one, so existing databases do not move.
type Shard struct {
	Scope
	K, N int
}

// Shards lists every shard of a database with n shards.
func (s Scope) Shards(n int) ([]Shard, error) {
	if err := validShards(n); err != nil {
		return nil, err
	}
	out := make([]Shard, n)
	for k := range out {
		out[k] = Shard{Scope: s, K: k, N: n}
	}
	return out, nil
}

// ShardFor is the shard of the document at path.
func (s Scope) ShardFor(path string, n int) (Shard, error) {
	k, err := ShardOf(path, n)
	return Shard{Scope: s, K: k, N: n}, err
}

func (sh Shard) dbPrefix() string {
	p := sh.envPrefix() + ".db." + sh.Database
	if sh.N > 1 {
		p += ".shard." + strconv.Itoa(sh.K)
	}
	return p
}

// Stream is the shard's commit log stream.
func (sh Shard) Stream() string {
	if sh.N <= 1 {
		return sh.Scope.Stream()
	}
	return sh.Scope.Stream() + "_S" + strconv.Itoa(sh.K)
}

// Prefix is the subject prefix of the shard's documents.
func (sh Shard) Prefix() string { return sh.dbPrefix() + ".doc" }

// ReadCheckPrefix is the subject prefix of the shard's read checks.
func (sh Shard) ReadCheckPrefix() string { return sh.dbPrefix() + ".readcheck" }

// Hold is Scope.Hold for the shard's log.
func (sh Shard) Hold() string { return sh.dbPrefix() + ".hold" }

// Document is the subject of a document in this shard. It fails if the
// document belongs to another shard.
func (sh Shard) Document(path string) (string, error) {
	k, err := ShardOf(path, max(sh.N, 1))
	if err != nil {
		return "", err
	}
	if k != sh.K {
		return "", fmt.Errorf("%w: %q is in shard %d, not %d", ErrInvalid, path, k, sh.K)
	}
	subj, err := sh.Scope.Document(path)
	if err != nil {
		return "", err
	}
	return sh.Prefix() + strings.TrimPrefix(subj, sh.Scope.Prefix()), nil
}

// DocumentPattern is Scope.DocumentPattern on this shard's subjects. A
// pattern matches documents in every shard, so each shard's consumer
// takes its own part.
func (sh Shard) DocumentPattern(pattern string) (string, error) {
	f, err := sh.Scope.DocumentPattern(pattern)
	if err != nil {
		return "", err
	}
	return sh.Prefix() + strings.TrimPrefix(f, sh.Scope.Prefix()), nil
}

// Rebase moves a filter on the database's documents, such as a compiled
// trigger, onto this shard's subjects. It reports false for a filter that
// is not on the database's documents.
func (sh Shard) Rebase(filter string) (string, bool) {
	p := sh.Scope.Prefix()
	if filter != p+".>" && !strings.HasPrefix(filter, p+".") {
		return "", false
	}
	return sh.Prefix() + strings.TrimPrefix(filter, p), true
}

// DocumentScope finds the database of a filter on its documents, such as a
// compiled document trigger in project env. It reports false for any other
// filter.
func DocumentScope(project, env, filter string) (Scope, bool) {
	t := strings.Split(filter, ".")
	if len(t) < 7 || t[0] != Root || t[1] != project || t[2] != env || t[3] != "db" || t[5] != "doc" {
		return Scope{}, false
	}
	s := Scope{Project: project, Env: env, Database: t[4]}
	if s.validate() != nil {
		return Scope{}, false
	}
	return s, true
}

// ParseShardDocument splits a document subject, sharded or not, into its
// scope, shard number (0 when unsharded) and path.
func ParseShardDocument(subj string) (Scope, int, string, error) {
	t := strings.Split(subj, ".")
	k := 0
	if len(t) > 7 && t[0] == Root && t[3] == "db" && t[5] == "shard" {
		n, err := strconv.Atoi(t[6])
		if err != nil || n < 0 || n >= MaxShards || strconv.Itoa(n) != t[6] {
			return Scope{}, 0, "", fmt.Errorf("%w: bad shard in %q", ErrInvalid, subj)
		}
		k = n
		t = append(t[:5:5], t[7:]...)
	}
	s, path, err := parseDocument(strings.Join(t, "."))
	return s, k, path, err
}
