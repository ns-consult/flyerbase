package firestoreapi

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/genproto/googleapis/type/latlng"
	"google.golang.org/grpc/metadata"
)

// Firestore value types travel in the Data API's type map (#317,
// ADR-0016), not in the document: on writes, masked updates, transforms,
// reads and realtime changes.
func TestTypeMapStorage(t *testing.T) {
	s := start(t)
	c := client(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	stored := func() (map[string]any, map[string]string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, s.data+"/v1/documents/cities/t?consistency=strong", nil)
		req.Header.Set("Authorization", "Bearer "+mapToken("Bearer owner", true))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		var d fbDoc
		if err := json.NewDecoder(res.Body).Decode(&d); err != nil || res.StatusCode != 200 {
			t.Fatalf("get: %d %v", res.StatusCode, err)
		}
		return d.Data, d.Types
	}
	at := time.Date(2026, 12, 23, 1, 2, 3, 456789000, time.UTC)
	ref := c.Doc("cities/sf")
	if _, err := c.Doc("cities/t").Set(ctx, map[string]any{
		"at": at, "blob": []byte("hi"), "ref": ref, "loc": &latlng.LatLng{Latitude: 1.5, Longitude: 2},
		"d": 2.0, "n": 2, "log": []any{"x", at}, "m": map[string]any{"odd key": at},
	}); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"at": "timestamp", "blob": "bytes", "ref": "reference", "loc": "geopoint",
		"d": "double", "log.1": "timestamp", "m.`odd key`": "timestamp"}
	data, types := stored()
	if !reflect.DeepEqual(types, want) {
		t.Fatalf("types %v, want %v", types, want)
	}
	if _, ok := data["_fstypes"]; ok {
		t.Fatal("the document still carries a _fstypes sidecar")
	}
	check := func(field string, wantType any) {
		t.Helper()
		snap, err := c.Doc("cities/t").Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		v, err := snap.DataAt(field)
		if err != nil {
			t.Fatal(err)
		}
		if reflect.TypeOf(v) != reflect.TypeOf(wantType) {
			t.Errorf("%s is %T, want %T", field, v, wantType)
		}
	}
	check("at", time.Time{})
	check("d", 0.0)
	check("n", int64(0))
	check("blob", []byte(nil))
	check("ref", ref)

	// A masked update replaces only the types it touches.
	if _, err := c.Doc("cities/t").Update(ctx, []firestore.Update{
		{Path: "at", Value: "now a string"}, {Path: "when", Value: at},
	}); err != nil {
		t.Fatal(err)
	}
	delete(want, "at")
	want["when"] = "timestamp"
	if _, types = stored(); !reflect.DeepEqual(types, want) {
		t.Fatalf("after update %v, want %v", types, want)
	}
	// A write whose fields go beyond its mask sends only the masked
	// fields' types.
	g := grpcClient(t, s)
	mctx := metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer owner"))
	if _, err := g.Commit(mctx, &pb.CommitRequest{Database: "projects/" + testProject + "/databases/(default)",
		Writes: []*pb.Write{{Operation: &pb.Write_Update{Update: &pb.Document{Name: root + "/cities/t", Fields: map[string]*pb.Value{
			"tag":  {ValueType: &pb.Value_StringValue{StringValue: "x"}},
			"blob": {ValueType: &pb.Value_BytesValue{BytesValue: []byte("not masked")}},
		}}}, UpdateMask: &pb.DocumentMask{FieldPaths: []string{"tag"}}}}}); err != nil {
		t.Fatal(err)
	}
	if _, types = stored(); !reflect.DeepEqual(types, want) {
		t.Fatalf("after merge %v, want %v", types, want)
	}
	// Transforms: a server timestamp, and an increment by a double.
	if _, err := c.Doc("cities/t").Update(ctx, []firestore.Update{
		{Path: "stamp", Value: firestore.ServerTimestamp}, {Path: "n", Value: firestore.Increment(1.0)},
	}); err != nil {
		t.Fatal(err)
	}
	want["stamp"], want["n"] = "timestamp", "double"
	if _, types = stored(); !reflect.DeepEqual(types, want) {
		t.Fatalf("after transforms %v, want %v", types, want)
	}
	check("n", 0.0)
	check("stamp", time.Time{})

	// A realtime change carries the types.
	it := c.Doc("cities/t").Snapshots(ctx)
	defer it.Stop()
	if _, err := it.Next(); err != nil {
		t.Fatal(err)
	}
	later := at.Add(time.Hour)
	if _, err := c.Doc("cities/t").Set(ctx, map[string]any{"at": later}, firestore.MergeAll); err != nil {
		t.Fatal(err)
	}
	for {
		snap, err := it.Next()
		if err != nil {
			t.Fatal(err)
		}
		v, _ := snap.DataAt("at")
		if s, ok := v.(string); ok && s == "now a string" {
			continue // the snapshot from before the write
		}
		if tm, ok := v.(time.Time); !ok || !tm.Equal(later) {
			t.Fatalf("realtime change: at = %T %v, want the timestamp %v", v, v, later)
		}
		if when, _ := snap.DataAt("when"); reflect.TypeOf(when) != reflect.TypeOf(time.Time{}) {
			t.Fatalf("realtime change: when = %T", when)
		}
		break
	}
	// A document entering a query view carries its types.
	qit := c.Collection("cities").Where("kind", "==", "q").Snapshots(ctx)
	defer qit.Stop()
	if _, err := qit.Next(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Doc("cities/q").Set(ctx, map[string]any{"kind": "q", "at": at}); err != nil {
		t.Fatal(err)
	}
	for {
		qs, err := qit.Next()
		if err != nil {
			t.Fatal(err)
		}
		if len(qs.Changes) == 0 {
			continue
		}
		v, _ := qs.Changes[0].Doc.DataAt("at")
		if _, ok := v.(time.Time); !ok {
			t.Fatalf("query change: at = %T %v, want a timestamp", v, v)
		}
		break
	}
}
