package firestoreapi

import (
	"context"
	"encoding/base64"
	"errors"
	"reflect"
	"testing"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	grpcstatus "google.golang.org/grpc/status"
)

// ListCollectionIds through the Admin SDKs' Collections calls, with pages,
// and refused to an ordinary user, as on Firestore.
func TestListCollectionIds(t *testing.T) {
	s := start(t)
	c := client(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, p := range []string{"cities/sf", "cities/sf/landmarks/l", "cities/sf/neighborhoods/n", "notes/a"} {
		if _, err := c.Doc(p).Set(ctx, map[string]any{"a": 1}); err != nil {
			t.Fatal(err)
		}
	}
	collect := func(next func() (string, error)) []string {
		t.Helper()
		var out []string
		for {
			id, err := next()
			if errors.Is(err, iterator.Done) {
				return out
			}
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, id)
		}
	}
	top := c.Collections(ctx)
	if got := collect(func() (string, error) {
		r, err := top.Next()
		if err != nil {
			return "", err
		}
		return r.ID, nil
	}); !reflect.DeepEqual(got, []string{"cities", "notes"}) {
		t.Errorf("top level %q", got)
	}
	sub := c.Doc("cities/sf").Collections(ctx)
	if got := collect(func() (string, error) {
		r, err := sub.Next()
		if err != nil {
			return "", err
		}
		return r.ID, nil
	}); !reflect.DeepEqual(got, []string{"landmarks", "neighborhoods"}) {
		t.Errorf("under cities/sf %q", got)
	}

	g := grpcClient(t, s)
	db := "projects/" + testProject + "/databases/(default)"
	owner := metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer owner"))
	page, err := g.ListCollectionIds(owner, &pb.ListCollectionIdsRequest{Parent: db + "/documents/cities/sf", PageSize: 1})
	if err != nil || !reflect.DeepEqual(page.GetCollectionIds(), []string{"landmarks"}) || page.GetNextPageToken() == "" {
		t.Fatalf("first page %v %v", page, err)
	}
	page, err = g.ListCollectionIds(owner, &pb.ListCollectionIdsRequest{Parent: db + "/documents/cities/sf", PageSize: 1, PageToken: page.GetNextPageToken()})
	if err != nil || !reflect.DeepEqual(page.GetCollectionIds(), []string{"neighborhoods"}) || page.GetNextPageToken() != "" {
		t.Fatalf("second page %v %v", page, err)
	}
	user := metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"alice"}`))))
	if _, err := g.ListCollectionIds(user, &pb.ListCollectionIdsRequest{Parent: db + "/documents"}); grpcstatus.Code(err) != codes.PermissionDenied {
		t.Fatalf("a user: %v, want PermissionDenied", err)
	}
}
