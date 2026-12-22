package erasure

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/projection"
)

// Map finds a user's personal data through the governance config's
// personal entries (ADR-0014, section 2), by querying the projection.
type Map struct {
	Store      *projection.Store
	Governance map[string]dataapi.Governance
}

// UserData is what Map finds for one uid.
type UserData struct {
	// Documents are the matching documents and every document under them.
	Documents []string `json:"documents"`
	// Objects are storage object keys from the objects patterns.
	Objects []string `json:"objects,omitempty"`
	// Unmapped are top-level collections that hold documents but have no
	// personal entry: the map cannot say whether they hold the user's data.
	Unmapped []string `json:"unmapped,omitempty"`
}

// User resolves uid into the documents and objects that hold its data.
func (m Map) User(ctx context.Context, uid string) (UserData, error) {
	if uid == "" || strings.Contains(uid, "/") {
		return UserData{}, fmt.Errorf("erasure: %q is not a uid", uid)
	}
	if m.Store == nil {
		return UserData{}, errors.New("erasure: no projection to find a user's data in")
	}
	var out UserData
	colls := make([]string, 0, len(m.Governance))
	for c := range m.Governance {
		colls = append(colls, c)
	}
	slices.Sort(colls)
	for _, c := range colls {
		p := m.Governance[c].Personal
		if p == nil || p.Subject == "none" {
			continue
		}
		roots, err := m.roots(ctx, c, *p, uid)
		if err != nil {
			return UserData{}, fmt.Errorf("erasure: %s: %w", c, err)
		}
		docs, err := m.subtrees(ctx, roots)
		if err != nil {
			return UserData{}, fmt.Errorf("erasure: %s: %w", c, err)
		}
		out.Documents = append(out.Documents, docs...)
		if p.Objects != "" {
			for _, r := range roots {
				k := strings.NewReplacer("{id}", path.Base(r), "{uid}", uid).Replace(p.Objects)
				out.Objects = append(out.Objects, k)
			}
		}
	}
	unmapped, err := m.unmapped(ctx)
	if err != nil {
		return UserData{}, err
	}
	out.Unmapped = unmapped
	slices.Sort(out.Documents)
	out.Documents = slices.Compact(out.Documents)
	slices.Sort(out.Objects)
	out.Objects = slices.Compact(out.Objects)
	if out.Documents == nil {
		out.Documents = []string{}
	}
	return out, nil
}

// roots are the live documents of top-level collection c (and its
// subcollections, which share its governance) that are about uid.
func (m Map) roots(ctx context.Context, c string, p dataapi.Personal, uid string) ([]string, error) {
	if p.Subject == "id" {
		var n int
		err := m.Store.Pool.QueryRow(ctx, `SELECT count(*) FROM documents WHERE path = $1 AND NOT deleted`, c+"/"+uid).Scan(&n)
		if err != nil || n == 0 {
			return nil, err
		}
		return []string{c + "/" + uid}, nil
	}
	field, _ := p.SubjectField()
	rows, err := m.Store.Pool.Query(ctx, `SELECT path FROM documents
		WHERE NOT deleted AND starts_with(path, $1) AND data #>> $2::text[] = $3`, c+"/", field, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// subtrees returns roots and every live document under them.
func (m Map) subtrees(ctx context.Context, roots []string) ([]string, error) {
	if len(roots) == 0 {
		return nil, nil
	}
	rows, err := m.Store.Pool.Query(ctx, `SELECT d.path FROM documents d, unnest($1::text[]) r
		WHERE NOT d.deleted AND (d.path = r OR starts_with(d.path, r || '/'))`, roots)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// unmapped lists top-level collections with live documents and no
// personal entry.
func (m Map) unmapped(ctx context.Context) ([]string, error) {
	rows, err := m.Store.Pool.Query(ctx, `SELECT DISTINCT split_part(path, '/', 1) FROM documents WHERE NOT deleted ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		if m.Governance[c].Personal == nil {
			out = append(out, c)
		}
	}
	return out, rows.Err()
}
