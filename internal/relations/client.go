// Package relations connects Flyerbase to OpenFGA, which answers
// relationship questions such as team membership and folder sharing.
//
// Tuples are written through the event log (relationship.v1.* events) and an
// Applier copies them into OpenFGA, so relationships replay with the data.
// The rules engine reads them through a ParentSource. See docs/rules.md.
package relations

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Tuple is one relationship: User has Relation on Object.
// Object and User are "type:id", or "type:id#relation" for a userset.
type Tuple struct {
	User     string `json:"user"`
	Relation string `json:"relation"`
	Object   string `json:"object"`
}

// Client is a small OpenFGA HTTP API client.
type Client struct {
	BaseURL string
	StoreID string
	ModelID string
	HTTP    *http.Client
}

func (c *Client) post(ctx context.Context, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Second}
	}
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return fmt.Errorf("openfga %s: %s: %s", path, res.Status, bytes.TrimSpace(msg))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}

// CreateStore creates a store and loads the model, returning a ready client.
// Used by tests and first-time setup; production stores are provisioned once.
func CreateStore(ctx context.Context, baseURL, name string, model json.RawMessage) (*Client, error) {
	c := &Client{BaseURL: baseURL}
	var st struct {
		ID string `json:"id"`
	}
	if err := c.post(ctx, "/stores", map[string]string{"name": name}, &st); err != nil {
		return nil, err
	}
	c.StoreID = st.ID
	var m struct {
		ID string `json:"authorization_model_id"`
	}
	if err := c.post(ctx, "/stores/"+st.ID+"/authorization-models", model, &m); err != nil {
		return nil, err
	}
	c.ModelID = m.ID
	return c, nil
}

// Write adds and removes tuples. Writing a tuple that exists, or deleting one
// that does not, is not an error, so replaying the log is safe.
func (c *Client) Write(ctx context.Context, add, remove []Tuple) error {
	req := map[string]any{"authorization_model_id": c.ModelID}
	if len(add) > 0 {
		req["writes"] = map[string]any{"tuple_keys": add, "on_duplicate": "ignore"}
	}
	if len(remove) > 0 {
		keys := make([]map[string]string, len(remove))
		for i, t := range remove {
			keys[i] = map[string]string{"user": t.User, "relation": t.Relation, "object": t.Object}
		}
		req["deletes"] = map[string]any{"tuple_keys": keys, "on_missing": "ignore"}
	}
	return c.post(ctx, "/stores/"+c.StoreID+"/write", req, nil)
}

// Check asks whether user has relation on object.
func (c *Client) Check(ctx context.Context, t Tuple) (bool, error) {
	var out struct {
		Allowed bool `json:"allowed"`
	}
	err := c.post(ctx, "/stores/"+c.StoreID+"/check", map[string]any{
		"authorization_model_id": c.ModelID, "tuple_key": t,
	}, &out)
	return out.Allowed, err
}

// ListObjects returns the objects of objectType on which user has relation,
// as "type:id" strings.
func (c *Client) ListObjects(ctx context.Context, user, relation, objectType string) ([]string, error) {
	var out struct {
		Objects []string `json:"objects"`
	}
	err := c.post(ctx, "/stores/"+c.StoreID+"/list-objects", map[string]any{
		"authorization_model_id": c.ModelID, "user": user, "relation": relation, "type": objectType,
	}, &out)
	return out.Objects, err
}
