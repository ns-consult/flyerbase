package realtime

import (
	"net/url"
	"testing"
	"time"
)

// A listener asked for consistency=strong starts from a snapshot with every
// write committed before it, even one the projection has not applied yet:
// a client that commits and then reads through a listener sees its write.
func TestStrongListenerSeesCommittedWrite(t *testing.T) {
	f, start := setupShardedPaused(t)
	const path = "posts/s1"
	f.write(t, "alice", "POST", path, doc("alice", true))
	// The projection starts only after the listeners have asked.
	time.AfterFunc(300*time.Millisecond, start)
	q := "query=" + url.QueryEscape(`{"collection":"posts","limit":10,"where":[{"field":"owner","op":"==","value":"alice"}]}`)
	for _, target := range []string{"doc=" + path, q} {
		s := f.listen(t, "alice", target+"&consistency=strong", "")
		snap := s.next(t)
		if snap.kind != "snapshot" || len(snap.data["documents"].([]any)) != 1 {
			t.Fatalf("%s: %+v", target, snap)
		}
	}
	if r := f.listen(t, "alice", "doc="+path+"&consistency=always", ""); r.status != 400 {
		t.Errorf("bad consistency: status %d", r.status)
	}
}
