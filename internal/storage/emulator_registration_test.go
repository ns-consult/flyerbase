package storage

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
)

type emulatorFilesPermit struct{}

func (emulatorFilesPermit) Evaluate(context.Context, rules.Request) (rules.Decision, error) {
	return rules.Decision{Allow: true, Revision: "test"}, nil
}

// An HTTP upload already has a generation. Seed a file without one the same
// way an import would, then register it through the API used by POST.
func TestEmulatorFilesRegistration(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	open := func() *API {
		t.Helper()
		store, err := NewLocalStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		return &API{Blobs: store, Rules: emulatorFilesPermit{}, Project: "demo", Env: "local", Source: "//flyerbase/projects/demo/envs/local/storage"}
	}
	api := open()
	p := caller.Principal{AuthType: event.AuthUser, ID: "ada"}
	for _, typ := range []string{"text/plain", "image/png"} {
		name := fmt.Sprintf("imports/item-%x", rand.Uint64())
		data := strings.Repeat(name, 1+rand.IntN(8))
		if err := api.Blobs.Put(ctx, "uploads/"+name, strings.NewReader(data), int64(len(data)), typ); err != nil {
			t.Fatal(err)
		}
		register := func() Object {
			t.Helper()
			obj, err := api.Register(ctx, p, "uploads", name, RegisterOptions{NoEvent: true})
			if err != nil {
				t.Fatal(err)
			}
			return obj
		}
		first := register()
		if !first.Registered || first.Generation == "" || first.Size != int64(len(data)) || first.ContentType != typ || first.MD5Hash == "" {
			t.Fatalf("first registration: %+v", first)
		}
		for _, when := range []string{"immediately", "after reopening"} {
			if when == "after reopening" {
				api = open()
			}
			got := register()
			if got.Registered || got.Generation != first.Generation || got.Size != first.Size || got.ContentType != typ || got.MD5Hash != first.MD5Hash {
				t.Errorf("%s: got %+v, want the existing file with generation %q", when, got, first.Generation)
			}
		}
	}
}
