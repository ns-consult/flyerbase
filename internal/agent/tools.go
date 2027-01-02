package agent

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/modelgw"
	"github.com/ns-consult/flyerbase/internal/query"
)

// Env is what a tool runs with: the session's credentials, the cause to
// stamp on writes, and the platform API addresses.
type Env struct {
	DataURL    string
	StorageURL string
	HTTP       *http.Client
	Creds      Credentials
	Session    *Session
	// Person is who the session acts for: the trigger's initiator when the
	// agent runs with delegation onBehalfOf, else empty. Swarm tools record
	// it on claims and verdicts so independence goes by person.
	Person string
	// Approval is the granted approval the current call runs under, set
	// only for a risk: high tool once the runtime has checked it.
	Approval string
	// Task is the swarm task the session holds, with what it has spent,
	// so swarm.complete and swarm.release record the spend on it.
	Task *HeldTask
}

// Data calls the Data API with the session's credentials and cause, for
// custom tools: method, path (such as /v1/query), request body and where
// to decode the answer.
func (e Env) Data(ctx context.Context, method, path string, in, out any) error {
	return e.data().do(ctx, method, path, in, out)
}

func (e Env) data() httpClient {
	c := e.Session.Cause()
	return httpClient{base: e.DataURL, http: e.HTTP, creds: e.Creds, cause: &c}
}

// Tool is one callable capability.
type Tool struct {
	Def modelgw.Tool
	// Writes marks a tool that changes something. A shadow revision does
	// not call it and gets a dry-run answer instead.
	Writes bool
	// NeedsApproval marks a risk: high grant: the call runs only under a
	// granted approval of it (see approval.go).
	NeedsApproval bool
	// Run executes a call. callID is stable across retries of the same
	// step, so tools use it as an idempotency key.
	Run func(ctx context.Context, env Env, callID string, input json.RawMessage) (any, error)
}

// Platform tools, granted by name in the Agent's spec.tools.
const (
	ToolDataGet    = "data.get"
	ToolDataQuery  = "data.query"
	ToolDataSearch = "data.search"
	ToolDataCreate = "data.create"
	ToolDataUpdate = "data.update"
)

// Custom tools a program registers beside the platform ones, keyed by the
// name an Agent grants. The checker's calendar tool is one.
type Custom map[string]Tool

// BuildTools returns the tools an agent is granted, in grant order. A
// grant naming an unknown tool is an error: nothing is silently dropped.
func BuildTools(a *v1alpha1.Agent, custom Custom) ([]Tool, error) {
	var out []Tool
	for _, g := range a.Spec.Tools {
		var t Tool
		switch g.Platform {
		case ToolDataGet:
			t = dataGet(g)
		case ToolDataQuery:
			t = dataQuery(g)
		case ToolDataSearch:
			t = dataSearch(g)
		case ToolDataCreate, ToolDataUpdate:
			sh, err := compileShape(g)
			if err != nil {
				return nil, err
			}
			if g.Platform == ToolDataCreate {
				t = dataCreate(g, sh)
			} else {
				t = dataUpdate(g, sh)
			}
		case "":
			if g.MCP == nil {
				return nil, fmt.Errorf("agent %s: a tool grant names no tool", a.Metadata.Name)
			}
			c, ok := custom[MCPKey(*g.MCP)]
			if !ok {
				return nil, fmt.Errorf("agent %s: mcp tool %q of %s is not connected (ConnectMCP)", a.Metadata.Name, g.MCP.Tool, g.MCP.Server)
			}
			t = c
		default:
			c, ok := custom[g.Platform]
			if !ok {
				return nil, fmt.Errorf("agent %s: no tool %q", a.Metadata.Name, g.Platform)
			}
			t = c
		}
		t.NeedsApproval = g.Risk == v1alpha1.RiskHigh
		out = append(out, t)
	}
	return out, nil
}

func schema(s string) json.RawMessage { return json.RawMessage(s) }

func toolName(platform string) string { return strings.ReplaceAll(platform, ".", "_") }

func collectionAllowed(g v1alpha1.ToolGrant, docPath string) error {
	coll := strings.SplitN(strings.Trim(docPath, "/"), "/", 2)[0]
	if len(g.Collections) > 0 && !slices.Contains(g.Collections, coll) {
		return fmt.Errorf("collection %q is not granted to this tool; granted: %v", coll, g.Collections)
	}
	return nil
}

func dataGet(g v1alpha1.ToolGrant) Tool {
	return Tool{
		Def: modelgw.Tool{Name: toolName(ToolDataGet), Description: "Read one document by path, such as events/abc.",
			InputSchema: schema(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)},
		Run: func(ctx context.Context, env Env, _ string, in json.RawMessage) (any, error) {
			var a struct{ Path string }
			if err := json.Unmarshal(in, &a); err != nil {
				return nil, err
			}
			if err := collectionAllowed(g, a.Path); err != nil {
				return nil, err
			}
			var out map[string]any
			// Strong, as every data tool read: the agent was likely
			// handed this document by an event a moment ago.
			err := env.data().do(ctx, http.MethodGet, "/v1/documents/"+a.Path+"?consistency=strong", nil, &out)
			return out, err
		},
	}
}

func dataQuery(g v1alpha1.ToolGrant) Tool {
	return Tool{
		Def: modelgw.Tool{Name: toolName(ToolDataQuery),
			Description: "Query one collection. Filters use ops ==, !=, <, <=, >, >=, in, array-contains. Returns matching documents.",
			InputSchema: schema(`{"type":"object","properties":{
"collection":{"type":"string"},
"where":{"type":"array","items":{"type":"object","properties":{"field":{"type":"string"},"op":{"type":"string"},"value":{}},"required":["field","op","value"]}},
"limit":{"type":"integer"}},"required":["collection"]}`)},
		Run: func(ctx context.Context, env Env, _ string, in json.RawMessage) (any, error) {
			var q map[string]any
			if err := json.Unmarshal(in, &q); err != nil {
				return nil, err
			}
			coll, _ := q["collection"].(string)
			if err := collectionAllowed(g, coll+"/x"); err != nil {
				return nil, err
			}
			q["consistency"] = "strong"
			var out map[string]any
			err := env.data().do(ctx, http.MethodPost, "/v1/query", q, &out)
			return out, err
		},
	}
}

// dataSearch finds documents by meaning through the Data API's search,
// which applies the list rule to each one for the agent's caller.
func dataSearch(g v1alpha1.ToolGrant) Tool {
	return Tool{
		Def: modelgw.Tool{Name: toolName(ToolDataSearch),
			Description: "Find the documents of a collection closest in meaning to a text, closest first, each with its distance (0 is closest). Use it to recall by topic rather than by exact field values.",
			InputSchema: schema(`{"type":"object","properties":{
"collection":` + collectionsSchema(g) + `,
"text":{"type":"string","description":"what to look for, in words"},
"limit":{"type":"integer","minimum":1,"maximum":50}},"required":["collection","text"]}`)},
		Run: func(ctx context.Context, env Env, _ string, in json.RawMessage) (any, error) {
			var a struct {
				Collection string `json:"collection"`
				Text       string `json:"text"`
				Limit      int    `json:"limit,omitempty"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return nil, err
			}
			if a.Collection == "" || strings.Contains(a.Collection, "/") || strings.TrimSpace(a.Text) == "" {
				return nil, errors.New("collection (a top-level collection) and text are required")
			}
			if err := collectionAllowed(g, a.Collection+"/x"); err != nil {
				return nil, err
			}
			var out map[string]any
			err := env.data().do(ctx, http.MethodPost, "/v1/search", a, &out)
			return out, err
		},
	}
}

// DocID derives a document id from a session and a tool call, so a
// retried step writes the same document instead of a second one.
func DocID(session, callID string) string {
	h := sha256.Sum256([]byte(session + "\x00" + callID))
	return hex.EncodeToString(h[:])[:20]
}

func collectionsSchema(g v1alpha1.ToolGrant) string {
	if len(g.Collections) == 0 {
		return `{"type":"string"}`
	}
	b, _ := json.Marshal(map[string]any{"type": "string", "enum": g.Collections})
	return string(b)
}

func dataCreate(g v1alpha1.ToolGrant, sh *shape) Tool {
	return Tool{
		Writes: true,
		Def: modelgw.Tool{Name: toolName(ToolDataCreate),
			Description: "Create a document in a collection. Returns its path." + setNote(g),
			InputSchema: schema(`{"type":"object","properties":{"collection":` + collectionsSchema(g) +
				`,"data":` + string(sh.raw) + `,"types":` + typesSchema + `},"required":["collection","data"]}`)},
		Run: func(ctx context.Context, env Env, callID string, in json.RawMessage) (any, error) {
			var a struct {
				Collection string
				Data       map[string]any
				Types      map[string]string
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return nil, err
			}
			p := a.Collection + "/" + DocID(env.Session.ID, callID)
			if err := collectionAllowed(g, p); err != nil {
				return nil, err
			}
			data, err := sh.check(a.Data, env.Session)
			if err != nil {
				return nil, err
			}
			if err := typesAllowed(g, a.Types); err != nil {
				return nil, err
			}
			var out map[string]any
			if len(a.Types) > 0 {
				out, err = writeTyped(ctx, env, dataapi.TypedWrite("create", p, data, a.Types, nil))
			} else {
				err = env.data().do(ctx, http.MethodPost, "/v1/documents/"+p, data, &out)
			}
			if StatusOf(err) == http.StatusConflict {
				// Already written by an earlier attempt of this step.
				return map[string]any{"path": p, "note": "already created"}, nil
			}
			return out, err
		},
	}
}

var typesSchema = func() string {
	help, _ := json.Marshal(dataapi.TypesHelp)
	return `{"type":"object","additionalProperties":{"type":"string","enum":["timestamp","reference","bytes","geopoint","double"]},"description":` + string(help) + `}`
}()

// typesAllowed refuses a type for a field that the platform sets.
func typesAllowed(g v1alpha1.ToolGrant, types map[string]string) error {
	for k := range types {
		segs, err := query.TypePath(k)
		if err != nil {
			return fmt.Errorf("types: %w", err)
		}
		if _, fixed := g.Set[segs[0]]; fixed {
			return fmt.Errorf("types: the platform sets %s itself", segs[0])
		}
	}
	return nil
}

// writeTyped sends a batch of one write and returns that write's result.
func writeTyped(ctx context.Context, env Env, batch any) (map[string]any, error) {
	var out struct{ Writes []map[string]any }
	if err := env.data().do(ctx, http.MethodPost, "/v1/batch", batch, &out); err != nil {
		return nil, err
	}
	if len(out.Writes) != 1 {
		return nil, fmt.Errorf("data api answer: %d results for one write", len(out.Writes))
	}
	return out.Writes[0], nil
}

func setNote(g v1alpha1.ToolGrant) string {
	if len(g.Set) == 0 {
		return ""
	}
	keys := make([]string, 0, len(g.Set))
	for k := range g.Set {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return " The platform sets " + strings.Join(keys, ", ") + " itself; do not send them."
}

func dataUpdate(g v1alpha1.ToolGrant, sh *shape) Tool {
	return Tool{
		Writes: true,
		Def: modelgw.Tool{Name: toolName(ToolDataUpdate),
			Description: "Set fields on an existing document. Only the fields given change." + fieldsNote(g) + setNote(g),
			InputSchema: schema(`{"type":"object","properties":{"path":{"type":"string"},"fields":` + string(sh.raw) + `,"types":` + typesSchema + `},"required":["path","fields"]}`)},
		Run: func(ctx context.Context, env Env, _ string, in json.RawMessage) (any, error) {
			var a struct {
				Path   string
				Fields map[string]any
				Types  map[string]string
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return nil, err
			}
			if err := collectionAllowed(g, a.Path); err != nil {
				return nil, err
			}
			fields, err := sh.check(a.Fields, env.Session)
			if err != nil {
				return nil, err
			}
			a.Fields = fields
			var mask []string
			for f := range a.Fields {
				if _, fixed := g.Set[f]; fixed {
					mask = append(mask, f)
					continue
				}
				if len(g.Fields) > 0 && !slices.Contains(g.Fields, f) {
					return nil, fmt.Errorf("field %q is not granted; granted: %v", f, g.Fields)
				}
				mask = append(mask, f)
			}
			slices.Sort(mask)
			if err := typesAllowed(g, a.Types); err != nil {
				return nil, err
			}
			if len(a.Types) > 0 {
				return writeTyped(ctx, env, dataapi.TypedWrite("update", a.Path, a.Fields, a.Types, mask))
			}
			var out map[string]any
			err = env.data().do(ctx, http.MethodPatch, "/v1/documents/"+a.Path+"?updateMask="+url.QueryEscape(strings.Join(mask, ",")), a.Fields, &out)
			return out, err
		},
	}
}

func fieldsNote(g v1alpha1.ToolGrant) string {
	if len(g.Fields) == 0 {
		return ""
	}
	return " Allowed fields: " + strings.Join(g.Fields, ", ") + "."
}

// fetchObject reads an object through the Storage API with the session's
// credentials, so the agent sees only what its principal may read.
func fetchObject(ctx context.Context, env Env, bucket, name string) (mediaType, b64 string, err error) {
	var signed struct{ URL string }
	c := httpClient{base: env.StorageURL, http: env.HTTP, creds: env.Creds}
	if err := c.do(ctx, http.MethodGet, "/v1/buckets/"+bucket+"/objects/"+name+"?alt=url", nil, &signed); err != nil {
		return "", "", fmt.Errorf("sign %s/%s: %w", bucket, name, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, signed.URL, nil)
	if err != nil {
		return "", "", err
	}
	hc := env.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(req)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("fetch %s/%s: %s", bucket, name, res.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, 10<<20))
	if err != nil {
		return "", "", err
	}
	return res.Header.Get("Content-Type"), base64.StdEncoding.EncodeToString(raw), nil
}
