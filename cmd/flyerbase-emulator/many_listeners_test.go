package main

import (
	"fmt"
	"testing"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
)

// Firebase's SDKs for Node put every app of a process on one connection, and
// each app with a listener keeps a stream open. None may be left waiting.
func TestManyListenersOnOneConnection(t *testing.T) {
	rules := rutImportRulesDir(t, "match /items/{id} { allow read; }")
	e := startRutEmulator(t, false, "-firestore-ruleset", rules)
	ctx := rutAuthCtx(t.Context(), "owner")
	const streams = 300
	answers := make(chan error, streams)
	for i := range streams {
		go func() {
			st, err := e.c.Listen(ctx)
			if err == nil {
				err = st.Send(&pb.ListenRequest{Database: e.db, TargetChange: &pb.ListenRequest_AddTarget{AddTarget: &pb.Target{
					TargetId: 1,
					TargetType: &pb.Target_Documents{Documents: &pb.Target_DocumentsTarget{
						Documents: []string{fmt.Sprintf("%s/items/d%d", e.root, i)}}},
				}}})
			}
			if err == nil {
				_, err = st.Recv()
			}
			answers <- err
		}()
	}
	timeout := time.After(30 * time.Second)
	for i := range streams {
		select {
		case err := <-answers:
			if err != nil {
				t.Fatal(err)
			}
		case <-timeout:
			t.Fatalf("%d of %d listeners got an answer", i, streams)
		}
	}
}
