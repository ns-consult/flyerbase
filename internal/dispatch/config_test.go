package dispatch

import (
	"testing"
	"time"
)

func TestParseConfig(t *testing.T) {
	ts, err := ParseConfig([]byte(`{"triggers": [{"name": "publish", "stream": "FB_DEMO_DEV_DB_DEFAULT",
		"filter": "fb.demo.dev.db.default.doc.events.*", "types": ["dev.flyerbase.document.v1.updated"],
		"url": "http://publisher.fb-demo-dev.svc", "backoff": ["1s", "10s"], "timeout": "15s", "ordered": true}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(ts) != 1 || ts[0].Timeout != 15*time.Second || len(ts[0].Backoff) != 2 || ts[0].Backoff[1] != 10*time.Second || !ts[0].Ordered {
		t.Fatalf("%+v", ts)
	}
	if _, err := ParseConfig([]byte(`{"triggers": [{"name": "x", "timeout": "soon"}]}`)); err == nil {
		t.Fatal("bad duration accepted")
	}
}
