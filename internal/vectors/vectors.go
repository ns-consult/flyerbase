// Package vectors is the semantic memory projection (#227): an index of
// embeddings built from the commit log, in Postgres with pgvector.
//
// A Spec names a collection, the fields whose text is embedded, and the
// Model that embeds them. Each Spec is its own generation: a table and a
// durable consumer named by the Spec's ID, built from the start of the
// log. Changing the fields or the Model makes a new generation beside the
// old one, which keeps serving until the new one has caught up, as with
// projection rebuilds.
package vectors

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Spec is one vector index over a collection.
type Spec struct {
	// Collection is a top-level collection, such as events.
	Collection string `json:"collection"`
	// Fields are the document fields whose text is embedded, in order;
	// dotted paths reach into maps (venue.name).
	Fields []string `json:"fields"`
	// Model is the model gateway's embedding Model.
	Model string `json:"model"`
	// Dimensions is the Model's vector length.
	Dimensions int `json:"dimensions"`
}

var (
	collRE  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)
	fieldRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)*$`)
)

// Validate checks a Spec.
func (s Spec) Validate() error {
	switch {
	case !collRE.MatchString(s.Collection):
		return fmt.Errorf("vectors: collection %q", s.Collection)
	case len(s.Fields) == 0:
		return fmt.Errorf("vectors: %s: no fields", s.Collection)
	case s.Model == "":
		return fmt.Errorf("vectors: %s: no model", s.Collection)
	case s.Dimensions < 1 || s.Dimensions > 16000:
		return fmt.Errorf("vectors: %s: dimensions must be between 1 and 16000", s.Collection)
	}
	for _, f := range s.Fields {
		if !fieldRE.MatchString(f) {
			return fmt.Errorf("vectors: %s: field %q", s.Collection, f)
		}
	}
	return nil
}

// ID identifies the generation: any change to the Spec is a new one.
func (s Spec) ID() string {
	b, _ := json.Marshal(s)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:6])
}

// Table is the generation's table.
func (s Spec) Table() string { return "fb_vectors_" + s.ID() }

// Durable is the generation's consumer.
func (s Spec) Durable() string { return "vectors-" + s.ID() }

// Text is what gets embedded for a document: the Spec's fields that hold
// text, numbers or lists of those, one per line. Empty means nothing to
// embed.
func (s Spec) Text(doc map[string]any) string {
	var lines []string
	for _, f := range s.Fields {
		var v any = doc
		for _, k := range strings.Split(f, ".") {
			m, ok := v.(map[string]any)
			if !ok {
				v = nil
				break
			}
			v = m[k]
		}
		if t := text(v); t != "" {
			lines = append(lines, t)
		}
	}
	return strings.Join(lines, "\n")
}

func text(v any) string {
	switch v := v.(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	case []any:
		var parts []string
		for _, e := range v {
			if t := text(e); t != "" {
				parts = append(parts, t)
			}
		}
		return strings.Join(parts, ", ")
	}
	return ""
}

func textHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:16])
}

// Store keeps vector generations in Postgres.
type Store struct {
	Pool *pgxpool.Pool
	// ExtSchema is where the vector extension lives. Default public.
	ExtSchema string
}

func (st *Store) ext() string {
	if st.ExtSchema == "" {
		return "public"
	}
	return pgx.Identifier{st.ExtSchema}.Sanitize()
}

// Migrate installs pgvector if needed and creates spec's generation.
func (st *Store) Migrate(ctx context.Context, spec Spec) error {
	if err := spec.Validate(); err != nil {
		return err
	}
	// Concurrent first installs can race on the catalog; the loser retries.
	var err error
	for range 3 {
		if _, err = st.Pool.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA "+st.ext()); err == nil {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("vectors: install pgvector: %w", err)
	}
	t := spec.Table()
	// CREATE ... IF NOT EXISTS is not safe against itself: one indexer per
	// shard migrates the same tables at once (ADR-0013), so serialize the
	// creates on a transaction-scoped advisory lock.
	err = pgx.BeginFunc(ctx, st.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('flyerbase.vectors.migrate'))`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS vector_generations (
			id text PRIMARY KEY, spec jsonb NOT NULL, applied bigint NOT NULL DEFAULT 0,
			created_at timestamptz NOT NULL DEFAULT now());
		CREATE TABLE IF NOT EXISTS %[1]s (
			path text PRIMARY KEY, seq bigint NOT NULL, text_hash text,
			embedding %[2]s.vector(%[3]d), updated_at timestamptz NOT NULL DEFAULT now());
		CREATE INDEX IF NOT EXISTS %[1]s_hnsw ON %[1]s USING hnsw (embedding %[2]s.vector_cosine_ops);`,
			t, st.ext(), spec.Dimensions))
		return err
	})
	if err != nil {
		return fmt.Errorf("vectors: create %s: %w", t, err)
	}
	raw, _ := json.Marshal(spec)
	_, err = st.Pool.Exec(ctx, `INSERT INTO vector_generations (id, spec) VALUES ($1, $2) ON CONFLICT (id) DO NOTHING`, spec.ID(), raw)
	return err
}

// Applied is the highest log sequence the generation has indexed.
func (st *Store) Applied(ctx context.Context, spec Spec) (uint64, error) {
	var n int64
	err := st.Pool.QueryRow(ctx, `SELECT applied FROM vector_generations WHERE id = $1`, spec.ID()).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return uint64(n), err //nolint:gosec // sequences are positive
}

// Hit is one search result.
type Hit struct {
	Path string
	// Distance is the cosine distance, 0 for the same direction.
	Distance float64
}

// Nearest returns the limit documents closest to v, closest first.
func (st *Store) Nearest(ctx context.Context, spec Spec, v []float32, limit int) ([]Hit, error) {
	if len(v) != spec.Dimensions {
		return nil, fmt.Errorf("vectors: query has %d dimensions, the index %d", len(v), spec.Dimensions)
	}
	rows, err := st.Pool.Query(ctx, fmt.Sprintf(`
		SELECT path, embedding OPERATOR(%[2]s.<=>) $1::%[2]s.vector AS d FROM %[1]s
		WHERE embedding IS NOT NULL ORDER BY d LIMIT $2`, spec.Table(), st.ext()), Literal(v), limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Hit, error) {
		var h Hit
		return h, r.Scan(&h.Path, &h.Distance)
	})
}

// Literal is v in pgvector's text form, [1,2,3].
func Literal(v []float32) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, f := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(f), 'g', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}

// row is one document's next state in the index.
type row struct {
	path string
	seq  int64
	text string // empty: a tombstone
}

// apply writes rows (one per path, the latest) and the applied sequence in
// one transaction. Rows whose text is unchanged keep their embedding;
// embed is called for the rest.
func (st *Store) apply(ctx context.Context, spec Spec, rows []row, last uint64, embed func([]string) ([][]float32, error)) (embedded int, err error) {
	t := spec.Table()
	paths := make([]string, len(rows))
	for i, r := range rows {
		paths[i] = r.path
	}
	have := map[string]string{}
	res, err := st.Pool.Query(ctx, fmt.Sprintf(`SELECT path, coalesce(text_hash, '') FROM %s WHERE path = ANY($1)`, t), paths)
	if err != nil {
		return 0, err
	}
	for res.Next() {
		var p, h string
		if err := res.Scan(&p, &h); err != nil {
			res.Close()
			return 0, err
		}
		have[p] = h
	}
	res.Close()
	if err := res.Err(); err != nil {
		return 0, err
	}

	var texts []string
	var need []int
	for i, r := range rows {
		if r.text != "" && have[r.path] != textHash(r.text) {
			texts, need = append(texts, r.text), append(need, i)
		}
	}
	vecs := make([]string, len(rows))
	if len(texts) > 0 {
		out, err := embed(texts)
		if err != nil {
			return 0, err
		}
		if len(out) != len(texts) {
			return 0, fmt.Errorf("vectors: %d embeddings for %d texts", len(out), len(texts))
		}
		for j, i := range need {
			if len(out[j]) != spec.Dimensions {
				return 0, fmt.Errorf("vectors: model %s gave %d dimensions, the index has %d", spec.Model, len(out[j]), spec.Dimensions)
			}
			vecs[i] = Literal(out[j])
		}
	}

	err = pgx.BeginFunc(ctx, st.Pool, func(tx pgx.Tx) error {
		for i, r := range rows {
			var q string
			var args []any
			switch {
			case r.text == "":
				q = fmt.Sprintf(`INSERT INTO %[1]s (path, seq, text_hash, embedding) VALUES ($1, $2, NULL, NULL)
					ON CONFLICT (path) DO UPDATE SET seq = excluded.seq, text_hash = NULL, embedding = NULL, updated_at = now()
					WHERE %[1]s.seq < excluded.seq`, t)
				args = []any{r.path, r.seq}
			case vecs[i] == "":
				// Same text as indexed: only the sequence moves.
				q = fmt.Sprintf(`UPDATE %[1]s SET seq = $2, updated_at = now() WHERE path = $1 AND seq < $2`, t)
				args = []any{r.path, r.seq}
			default:
				q = fmt.Sprintf(`INSERT INTO %[1]s (path, seq, text_hash, embedding) VALUES ($1, $2, $3, $4::%[2]s.vector)
					ON CONFLICT (path) DO UPDATE SET seq = excluded.seq, text_hash = excluded.text_hash,
					embedding = excluded.embedding, updated_at = now() WHERE %[1]s.seq < excluded.seq`, t, st.ext())
				args = []any{r.path, r.seq, textHash(r.text), vecs[i]}
			}
			if _, err := tx.Exec(ctx, q, args...); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `UPDATE vector_generations SET applied = GREATEST(applied, $2) WHERE id = $1`, spec.ID(), int64(last)) //nolint:gosec // sequences fit
		return err
	})
	return len(texts), err
}

// latest keeps the last row per path, in first-seen order.
func latest(rows []row) []row {
	idx := map[string]int{}
	var out []row
	for _, r := range rows {
		if i, ok := idx[r.path]; ok {
			out[i] = r
			continue
		}
		idx[r.path] = len(out)
		out = append(out, r)
	}
	slices.SortStableFunc(out, func(a, b row) int { return strings.Compare(a.path, b.path) })
	return out
}

// LoadSpecs reads a JSON list of Specs (flyerbase-data -vectors) and
// checks each. Two Specs may index the same collection, as old and new
// generations do while one replaces the other.
func LoadSpecs(r io.Reader) ([]Spec, error) {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	var specs []Spec
	if err := dec.Decode(&specs); err != nil {
		return nil, fmt.Errorf("vectors: %w", err)
	}
	seen := map[string]bool{}
	for _, s := range specs {
		if err := s.Validate(); err != nil {
			return nil, err
		}
		if seen[s.ID()] {
			return nil, fmt.Errorf("vectors: %s is listed twice", s.Collection)
		}
		seen[s.ID()] = true
	}
	return specs, nil
}
