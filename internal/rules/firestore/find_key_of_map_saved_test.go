package firestore_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// TestFindKeyOfMapSavedLookup replays an unchanged import generated at ce6683d2.
// Its dynamic lookup used list membership until the owner re-imported the rule.
func TestFindKeyOfMapSavedLookup(t *testing.T) {
	dir := t.TempDir()
	for name, data := range map[string]string{
		"paths.json": `{"version":1,"source":"firestore.rules","types":[{"name":"Projects","template":"projects/{id}","collection":"projects","fields":{"members":{"kind":"String"},"roles":{"kind":"DynMap"}},"values":["v1"]}],"matches":["projects/{id}"],"workloads":true,"values":[{"name":"v1","kind":"pickIn","parts":[{"field":"roles","doc":"resource"}],"key":{"auth":"uid"},"list":{"field":"members","doc":"resource"},"default":null}],"token":{}}`,
		"policies.cedar": `
@id("fs-L5-Projects")
permit (
  principal,
  action in [Action::"get"],
  resource is Projects
)
when {
  ((action == Action::"list" || resource has __keys__) && ((context has values && context.values has v1 && context.values.v1)))
};

@id("fs-workloads")
permit (principal is Workload, action, resource);

@id("fs-delegated-agents")
permit (principal is Agent, action, resource)
when { principal has onBehalfOf };
`,
		"schema.cedarschema": `
entity Collection;
entity User = {
  "uid"?: String,
  "token"?: {},
};
entity Guest;
entity Agent = {
  "onBehalfOf"?: String,
};
entity Workload;

type Projects__Data = {
  "members"?: String,
  "__keys__"?: Set<String>,
};
entity Projects in [Collection] = {
  "members"?: String,
  "__keys__"?: Set<String>,
  "__next__"?: Projects__Data,
};

type FirestoreContext = {
  "now": datetime,
  "values"?: {
    "v1"?: Bool,
  },
  "updateMask"?: Set<String>,
  "limit"?: Long,
  "offset"?: Long,
  "search"?: Bool,
};

action get, list, create, update, delete appliesTo {
  principal: [User, Guest, Agent, Workload],
  resource: [Projects],
  context: FirestoreContext,
};
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	eng := rules.New(rs)
	req := findKeyOfMapReq{action: "get", path: "projects/p1", uid: "alice", old: map[string]any{
		"roles": map[string]any{"alice": "editor"}, "members": []any{"editor"},
	}}
	if !findKeyOfMapEval(t, eng, m, req) {
		t.Fatal("saved import lost list membership")
	}
	req.old["members"] = map[string]any{"editor": true}
	if findKeyOfMapEval(t, eng, m, req) {
		t.Error("saved import gained map membership without re-import")
	}
}
