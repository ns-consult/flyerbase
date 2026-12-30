package dataapi

import (
	"errors"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
)

// A document's times go up with its versions, whatever the clocks say, and
// ifUpdateTime names one of them (issue #1160).
func TestUpdateTimes(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	p := Principal{ID: "alice", AuthType: event.AuthUser}
	const path = "posts/t1"
	// Another replica, whose clock is an hour ahead, wrote the document.
	ahead := time.Now().UTC().Truncate(time.Microsecond).Add(time.Hour)
	ev, err := event.New(event.DocumentCreated, "documents/"+path, event.Origin{Source: "//test", AuthType: event.AuthSystem},
		event.DocumentData{New: map[string]any{"owner": "alice", "title": "a", "visibility": "public", "published": true, "readers": []any{}}})
	if err != nil {
		t.Fatal(err)
	}
	ev.Time = ahead
	if _, err := f.log.Append(ctx, path, 0, ev); err != nil {
		t.Fatal(err)
	}
	title := func(s string, at *time.Time) (WriteResult, error) {
		res, err := f.api.Commit(ctx, p, CommitRequest{Writes: []BatchWrite{{Op: "update", Path: path, Data: map[string]any{"title": s},
			Transforms: []Transform{{Field: "body", Op: TransformServerTimestamp}}, IfUpdateTime: at}}})
		if err != nil {
			return WriteResult{}, err
		}
		return res.Writes[0], nil
	}
	second, err := title("b", nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := ahead.Add(time.Microsecond); !second.UpdateTime.Equal(want) || second.TransformResults[0] != want.Format("2006-01-02T15:04:05.000000Z") {
		t.Fatalf("the second write is of %v, its timestamp %v, want %v", second.UpdateTime, second.TransformResults, want)
	}

	var conflict *VersionConflict
	if _, err := title("c", &ahead); !errors.As(err, &conflict) || conflict.Path != path {
		t.Fatalf("with the time of the first write: %v", err)
	}
	third, err := title("c", &second.UpdateTime)
	if err != nil {
		t.Fatal(err)
	}
	// Over HTTP too, and for a document that isn't there any more.
	remove := map[string]any{"writes": []any{map[string]any{"op": "delete", "path": path, "ifUpdateTime": third.UpdateTime}}}
	if code, body := f.post(t, "alice", "/v1/batch", remove); code != 200 {
		t.Fatalf("delete: %d %v", code, body)
	}
	if _, err := title("d", &third.UpdateTime); !errors.As(err, &conflict) {
		t.Fatalf("an update of a deleted document: %v", err)
	}
}
