package firestoreapi

import (
	"context"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Firestore's own Go library sees real times (issue #1160): of the write, equal to
// what serverTimestamp stored, in reads, queries, commits and snapshots.
func TestCommitTimesAreReal(t *testing.T) {
	s := start(t)
	c := client(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	doc := c.Doc("notes/o1")
	near := func(what string, at time.Time) {
		t.Helper()
		if d := time.Since(at); d < -time.Second || d > 30*time.Second {
			t.Fatalf("%s is %v, %v ago", what, at, d)
		}
	}
	stamped := func(d *firestore.DocumentSnapshot) time.Time {
		t.Helper()
		at, _ := d.Data()["at"].(time.Time)
		return at
	}

	snaps := doc.Snapshots(ctx)
	defer snaps.Stop()
	if d, err := snaps.Next(); err != nil || d.Exists() {
		t.Fatalf("the first snapshot is %v, %v", d, err)
	}
	wr, err := doc.Set(ctx, map[string]any{"n": 1, "at": firestore.ServerTimestamp})
	if err != nil {
		t.Fatal(err)
	}
	near("the write's time", wr.UpdateTime)
	created := wr.UpdateTime
	d, err := doc.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !d.UpdateTime.Equal(created) || !d.CreateTime.Equal(created) || !stamped(d).Equal(created) || d.ReadTime.Before(created) {
		t.Fatalf("written at %v, created %v, updated %v, stamped %v, read %v", created, d.CreateTime, d.UpdateTime, stamped(d), d.ReadTime)
	}
	near("the read time", d.ReadTime)
	snap, err := snaps.Next()
	if err != nil || !snap.UpdateTime.Equal(created) || !snap.CreateTime.Equal(created) {
		t.Fatalf("the snapshot is %+v, %v", snap, err)
	}
	near("the snapshot's read time", snap.ReadTime)

	// Two writes to one document in a commit are put together before they are sent.
	err = c.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		if err := tx.Set(doc, map[string]any{"n": 2, "old": firestore.ServerTimestamp}, firestore.MergeAll); err != nil {
			return err
		}
		return tx.Update(doc, []firestore.Update{{Path: "at", Value: firestore.ServerTimestamp}, {Path: "old", Value: "replaced"}})
	})
	if err != nil {
		t.Fatal(err)
	}
	d2, err := doc.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !d2.CreateTime.Equal(created) || !d2.UpdateTime.After(created) || !stamped(d2).Equal(d2.UpdateTime) || d2.Data()["old"] != "replaced" {
		t.Fatalf("created %v, updated %v: %v", d2.CreateTime, d2.UpdateTime, d2.Data())
	}
	if snap, err = snaps.Next(); err != nil || !snap.UpdateTime.Equal(d2.UpdateTime) || !snap.CreateTime.Equal(created) {
		t.Fatalf("the snapshot is %+v, %v", snap, err)
	}
	all, err := c.Collection("notes").Documents(ctx).GetAll()
	if err != nil || len(all) != 1 || !all[0].UpdateTime.Equal(d2.UpdateTime) || all[0].ReadTime.Before(d2.UpdateTime) {
		t.Fatalf("the query gives %+v, %v", all, err)
	}

	// An update time from a read holds until the next write, for each kind of write.
	up := []firestore.Update{{Path: "n", Value: 3}}
	if _, err := doc.Update(ctx, up, firestore.LastUpdateTime(created)); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("an update from before the last write: %v", err)
	}
	wr, err = doc.Update(ctx, up, firestore.LastUpdateTime(d2.UpdateTime))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := doc.Delete(ctx, firestore.LastUpdateTime(d2.UpdateTime)); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("a delete from before the last write: %v", err)
	}
	if _, err := doc.Delete(ctx, firestore.LastUpdateTime(wr.UpdateTime)); err != nil {
		t.Fatal(err)
	}
	if _, err := doc.Update(ctx, up, firestore.LastUpdateTime(wr.UpdateTime)); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("an update of a deleted document: %v", err)
	}
}

// The browser and mobile SDKs' cache goes by times that follow the log, in what
// they listen to and in their writes' results. The time of a precondition can be
// one of those too: a client's transaction reads real ones, an older one not.
func TestCacheTimesFollowTheLog(t *testing.T) {
	s := start(t)
	g := grpcClient(t, s)
	ctx, cancel := context.WithTimeout(metadata.NewOutgoingContext(context.Background(),
		metadata.Pairs("authorization", "Bearer owner", "x-goog-api-client", "gl-js/ fire/12.7.0")), 30*time.Second)
	defer cancel()
	db, name := "projects/"+testProject+"/databases/(default)", root+"/notes/x"
	set := func(n int64, pre *timestamppb.Timestamp) *pb.Write {
		w := &pb.Write{Operation: &pb.Write_Update{Update: &pb.Document{Name: name, Fields: map[string]*pb.Value{"n": {ValueType: &pb.Value_IntegerValue{IntegerValue: n}}}}}}
		if pre != nil {
			w.CurrentDocument = &pb.Precondition{ConditionType: &pb.Precondition_UpdateTime{UpdateTime: pre}}
		}
		return w
	}
	ws, err := g.Write(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.Send(&pb.WriteRequest{Database: db}); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.Recv(); err != nil {
		t.Fatal(err)
	}
	if err := ws.Send(&pb.WriteRequest{Writes: []*pb.Write{set(1, nil)}}); err != nil {
		t.Fatal(err)
	}
	acked, err := ws.Recv()
	if err != nil {
		t.Fatal(err)
	}
	ls, err := g.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := ls.Send(&pb.ListenRequest{Database: db, TargetChange: &pb.ListenRequest_AddTarget{AddTarget: &pb.Target{
		TargetId: 1, TargetType: &pb.Target_Documents{Documents: &pb.Target_DocumentsTarget{Documents: []string{name}}},
	}}}); err != nil {
		t.Fatal(err)
	}
	var heard *pb.Document
	for heard == nil {
		r, err := ls.Recv()
		if err != nil {
			t.Fatal(err)
		}
		heard = r.GetDocumentChange().GetDocument()
	}
	version := acked.GetWriteResults()[0].GetUpdateTime()
	if timeVersion(version) != 1 || !version.AsTime().Equal(heard.GetUpdateTime().AsTime()) || !version.AsTime().Equal(acked.GetCommitTime().AsTime()) {
		t.Fatalf("written at %v, committed at %v, heard at %v", version.AsTime(), acked.GetCommitTime().AsTime(), heard.GetUpdateTime().AsTime())
	}

	read, err := g.GetDocument(ctx, &pb.GetDocumentRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(read.GetUpdateTime().AsTime()); d > 30*time.Second {
		t.Fatalf("read a document that changed %v ago", d)
	}
	commit := func(w *pb.Write) (*pb.CommitResponse, error) {
		return g.Commit(ctx, &pb.CommitRequest{Database: db, Writes: []*pb.Write{w}})
	}
	if _, err := commit(set(2, read.GetUpdateTime())); err != nil {
		t.Fatalf("with the time of a read: %v", err)
	}
	if _, err := commit(set(3, version)); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("with an old time that follows the log: %v", err)
	}
	if _, err := commit(set(3, versionTime(2))); err != nil {
		t.Fatalf("with the current time that follows the log: %v", err)
	}
	verify := &pb.Write{CurrentDocument: &pb.Precondition{ConditionType: &pb.Precondition_UpdateTime{UpdateTime: read.GetUpdateTime()}}}
	setVerify(verify, name)
	if _, err := commit(verify); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("a transaction that read an older document: %v", err)
	}
	if read, err = g.GetDocument(ctx, &pb.GetDocumentRequest{Name: name}); err != nil {
		t.Fatal(err)
	}
	verify.CurrentDocument = &pb.Precondition{ConditionType: &pb.Precondition_UpdateTime{UpdateTime: read.GetUpdateTime()}}
	if _, err := commit(verify); err != nil {
		t.Fatalf("a transaction that read the current document: %v", err)
	}
}
