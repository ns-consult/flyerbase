package flyerbase_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

// typesOf is the type map of a document, as the Data API has it.
func typesOf(t *testing.T, base, tok, path string) (data map[string]any, types map[string]string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, base+"/v1/documents/"+path+"?consistency=strong", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var d struct {
		Data  map[string]any    `json:"data"`
		Types map[string]string `json:"types"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&d); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %d %v", path, resp.StatusCode, err)
	}
	return d.Data, d.Types
}

func TestValuesKeepTheirTypes(t *testing.T) {
	base := emulator(t, "-rules", "../../web-firestore/test/rules", "-types", "table=Row")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	tok := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"worker","kind":"workload","roles":["test"]}`))
	db := flyerbase.New(base, flyerbase.StaticToken(tok))
	at := time.Date(2026, 5, 1, 12, 0, 0, 1000, time.FixedZone("", 2*3600))
	fields := flyerbase.Data{
		"owner": "alice", "title": "types",
		"at": at, "photo": []byte{1, 2}, "author": db.Doc("people/alice"), "place": flyerbase.GeoPoint{Latitude: 1.5, Longitude: -2},
		"none": math.NaN(), "most": math.Inf(-1), "log": []any{map[string]any{"at": &at, "odd.name`": at}}, "days": []time.Time{at},
	}
	ref := db.Doc("table/types")
	if _, err := ref.Create(ctx, fields); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"at": "timestamp", "photo": "bytes", "author": "reference", "place": "geopoint", "none": "double", "most": "double",
		"log.0.at": "timestamp", "log.0.`odd.name\\``": "timestamp", "days.0": "timestamp",
	}
	data, types := typesOf(t, base, tok, "table/types")
	if !reflect.DeepEqual(types, want) || data["at"] != "2026-05-01T10:00:00.000001Z" || data["author"] != "people/alice" {
		t.Fatalf("stored %v with the types %v", data, types)
	}

	// What is read can be written back, and is what it was.
	s, err := ref.Get(ctx, flyerbase.Strong())
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := s.Data["at"].(time.Time); !ok || !got.Equal(at) {
		t.Errorf("at is %#v", s.Data["at"])
	}
	if got := s.Data["author"].(flyerbase.DocumentRef); got.Path != "people/alice" {
		t.Errorf("author is %#v", got)
	}
	if n := s.Data["none"].(float64); !math.IsNaN(n) || s.Data["most"] != math.Inf(-1) {
		t.Errorf("none is %v and most %v", n, s.Data["most"])
	}
	if !reflect.DeepEqual(s.Data["photo"], []byte{1, 2}) || s.Data["place"] != (flyerbase.GeoPoint{Latitude: 1.5, Longitude: -2}) {
		t.Errorf("photo is %v and place %v", s.Data["photo"], s.Data["place"])
	}
	var v struct {
		At     time.Time
		Photo  []byte
		Author string
		Place  flyerbase.GeoPoint
	}
	delete(s.Data, "none")
	delete(s.Data, "most")
	if err := s.DataTo(&v); err != nil || !v.At.Equal(at) || len(v.Photo) != 2 || v.Author != "people/alice" || v.Place.Latitude != 1.5 {
		t.Errorf("DataTo: %+v, %v", v, err)
	}
	delete(want, "none")
	delete(want, "most")
	_, err = db.RunTransaction(ctx, func(ctx context.Context, tx *flyerbase.Tx) error {
		s, err := tx.Get(ctx, ref)
		if err != nil {
			return err
		}
		delete(s.Data, "none")
		delete(s.Data, "most")
		s.Data["title"] = "again"
		tx.Set(ref, s.Data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if data, types = typesOf(t, base, tok, "table/types"); data["title"] != "again" || !reflect.DeepEqual(types, want) {
		t.Errorf("after the transaction: %v with the types %v", data, types)
	}

	// Conditions and single fields, with a type and without one.
	if _, err := ref.Set(ctx, s.Data, flyerbase.IfVersion(s.Version)); !errors.Is(err, flyerbase.ErrConflict) {
		t.Errorf("a write of an old version: %v", err)
	}
	if _, err := ref.Update(ctx, flyerbase.Data{"meta.seen": at, "log": nil}); err != nil {
		t.Fatal(err)
	}
	later := at.Add(time.Hour)
	if _, err := db.Batch().Merge(ref, flyerbase.Data{"meta.last": later}, flyerbase.With(flyerbase.ArrayUnion("days", at, later))).Commit(ctx); err != nil {
		t.Fatal(err)
	}
	delete(want, "log.0.at")
	delete(want, "log.0.`odd.name\\``")
	want["meta.seen"], want["meta.last"], want["days.1"] = "timestamp", "timestamp", "timestamp"
	if data, types = typesOf(t, base, tok, "table/types"); !reflect.DeepEqual(types, want) || len(data["days"].([]any)) != 2 {
		t.Errorf("after the updates: %v with the types %v", data, types)
	}

	// Filters, in whatever zone the time is.
	mine := db.Collection("table").Where(flyerbase.Where("owner", "==", "alice")).Limit(10).Strong()
	for _, f := range []flyerbase.Filter{
		flyerbase.Where("at", "==", at), flyerbase.Where("at", ">=", at.UTC()), flyerbase.Where("meta.last", "in", []time.Time{later}),
		flyerbase.Where("days", "array-contains", later), flyerbase.Where("author", "==", db.Doc("people/alice")), flyerbase.Where("photo", "==", []byte{1, 2}),
	} {
		p, err := mine.Where(f).Get(ctx)
		if err != nil || len(p.Documents) != 1 {
			t.Errorf("%s %s: %v, %v", f.Field, f.Op, p, err)
			continue
		}
		if _, ok := p.Documents[0].Data["at"].(time.Time); !ok {
			t.Errorf("a query's at is %#v", p.Documents[0].Data["at"])
		}
	}
	if p, err := mine.Where(flyerbase.Where("at", ">", at)).Get(ctx); err != nil || len(p.Documents) != 0 {
		t.Errorf("at > at: %v, %v", p, err)
	}

	l := ref.Listen(ctx)
	defer l.Close()
	for _, title := range []string{"", "heard"} {
		if title != "" {
			if _, err := ref.Update(ctx, flyerbase.Data{"title": title}); err != nil {
				t.Fatal(err)
			}
		}
		view, err := l.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := view.Docs[0].Data["at"].(time.Time); !ok {
			t.Errorf("a listener's at is %#v", view.Docs[0].Data["at"])
		}
	}
}
