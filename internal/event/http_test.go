package event

import (
	"bytes"
	"net/http"
	"reflect"
	"testing"
)

func TestHTTPBinaryRoundTrip(t *testing.T) {
	e, err := New(ObjectFinalized, "buckets/uploads/objects/flyers/alice/a.png",
		Origin{Source: "//test", AuthType: AuthUser, AuthID: "alice"}, ObjectData{Bucket: "uploads", Name: "flyers/alice/a.png"})
	if err != nil {
		t.Fatal(err)
	}
	e.Taint, e.Sequence = "untrusted-content", "42"
	r, _ := http.NewRequest("POST", "http://x", bytes.NewReader(e.Data))
	ToHTTP(e, r)
	got, err := FromHTTP(r)
	if err != nil {
		t.Fatal(err)
	}
	e.Time, got.Time = e.Time.UTC(), got.Time.UTC()
	if !reflect.DeepEqual(e, got) {
		t.Fatalf("\nwant %+v\ngot  %+v", e, got)
	}
}
