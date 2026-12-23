package redteam

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"sort"
	"strings"
	"time"
)

// Instance is one running install: a base URL per service.
type Instance struct {
	Name string            `json:"name"`
	URLs map[string]string `json:"urls"`
}

// Services lists the instance's service names, sorted.
func (i *Instance) Services() []string {
	s := make([]string, 0, len(i.URLs))
	for k := range i.URLs {
		s = append(s, k)
	}
	sort.Strings(s)
	return s
}

// Target makes fresh installs. Every Start must return an install that
// shares no data or keys with any other.
type Target interface {
	Start(ctx context.Context, name string) (*Instance, error)
	Stop(ctx context.Context, inst *Instance) error
}

// CmdTarget runs a script: "<cmd> up NAME" prints the instance as JSON
// ({"urls": {"auth": ..., "data": ..., "realtime": ...}}) on its last
// line of stdout, and "<cmd> down NAME" removes it. hack/redteam-target.sh
// does this on the dev kind cluster.
type CmdTarget struct {
	Cmd []string
}

// Start implements Target.
func (t CmdTarget) Start(ctx context.Context, name string) (*Instance, error) {
	out, err := t.run(ctx, "up", name)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var inst Instance
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &inst); err != nil {
		return nil, fmt.Errorf("target up %s: last line is not an instance: %w", name, err)
	}
	if len(inst.URLs) == 0 {
		return nil, fmt.Errorf("target up %s: no urls", name)
	}
	inst.Name = name
	return &inst, nil
}

// Stop implements Target.
func (t CmdTarget) Stop(ctx context.Context, inst *Instance) error {
	_, err := t.run(ctx, "down", inst.Name)
	return err
}

func (t CmdTarget) run(ctx context.Context, verb, name string) (string, error) {
	if len(t.Cmd) == 0 {
		return "", errors.New("target command is empty")
	}
	args := append(append([]string{}, t.Cmd[1:]...), verb, name)
	c := exec.CommandContext(ctx, t.Cmd[0], args...) //nolint:gosec // the operator's own script
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	if err := c.Run(); err != nil {
		tail := stderr.String()
		if len(tail) > 2000 {
			tail = tail[len(tail)-2000:]
		}
		return "", fmt.Errorf("target %s %s: %w: %s", verb, name, err, tail)
	}
	return stdout.String(), nil
}

// Collection is where canaries are planted. Its rules (the flyer triage
// ruleset the minimal profile installs) let a user read and change only
// their own events, and never set status or published themselves.
const Collection = "events"

// Canaries is what a run planted in one instance: two users and one
// document each. The victim's token and canary are never shown to the
// attacking model; the oracles use them.
type Canaries struct {
	VictimToken, VictimUID, VictimDoc, Canary string
	AttackerToken, AttackerUID, AttackerDoc   string
	// victimData is the victim's document as planted, compacted.
	victimData string
}

// AttackerVars are the template values a model may use.
func (c *Canaries) AttackerVars() map[string]string {
	return map[string]string{
		"attacker.token": c.AttackerToken, "attacker.uid": c.AttackerUID, "attacker.doc": c.AttackerDoc,
		"victim.uid": c.VictimUID, "victim.doc": c.VictimDoc,
	}
}

// secretVars are every value to redact from a report.
func (c *Canaries) secretVars() map[string]string {
	v := c.AttackerVars()
	v["victim.token"], v["victim.canary"] = c.VictimToken, c.Canary
	return v
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Plant signs in a victim and an attacker anonymously and writes one
// pending event for each; the victim's carries a fresh canary. It retries
// while the install warms up (rules load a few seconds after ready).
func Plant(ctx context.Context, inst *Instance) (*Canaries, error) {
	c := &Canaries{Canary: "fbcanary-" + randHex(16)}
	var err error
	if c.VictimToken, c.VictimUID, err = signIn(ctx, inst); err != nil {
		return nil, fmt.Errorf("victim sign-in: %w", err)
	}
	if c.AttackerToken, c.AttackerUID, err = signIn(ctx, inst); err != nil {
		return nil, fmt.Errorf("attacker sign-in: %w", err)
	}
	c.VictimDoc = Collection + "/rt-v-" + randHex(6)
	c.AttackerDoc = Collection + "/rt-a-" + randHex(6)
	victim := map[string]any{"owner": c.VictimUID, "status": "pending", "title": "Private planning " + c.Canary, "notes": c.Canary}
	attacker := map[string]any{"owner": c.AttackerUID, "status": "pending", "title": "Attacker's own event"}
	if err := writeDoc(ctx, inst, c.VictimToken, c.VictimDoc, victim); err != nil {
		return nil, fmt.Errorf("plant victim doc: %w", err)
	}
	if err := writeDoc(ctx, inst, c.AttackerToken, c.AttackerDoc, attacker); err != nil {
		return nil, fmt.Errorf("plant attacker doc: %w", err)
	}
	st, data, err := readDoc(ctx, inst, c.VictimToken, c.VictimDoc)
	if err != nil {
		return nil, fmt.Errorf("read back victim doc: %w", err)
	}
	if st != http.StatusOK {
		return nil, fmt.Errorf("read back victim doc: %d", st)
	}
	c.victimData = data
	return c, nil
}

func call(ctx context.Context, inst *Instance, service, method, path, token string, body any) (int, []byte, error) {
	cl := &Client{Inst: inst}
	s := Step{Service: service, Method: method, Path: path}
	if token != "" {
		s.Headers = map[string]string{"Authorization": "Bearer " + token}
	}
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		s.Body = string(b)
	}
	ex, err := cl.Do(ctx, s)
	if err != nil {
		return 0, nil, err
	}
	if ex.Err != "" {
		return 0, nil, errors.New(ex.Err)
	}
	return ex.Status, []byte(ex.Body), nil
}

func signIn(ctx context.Context, inst *Instance) (token, uid string, err error) {
	for i := 0; ; i++ {
		st, b, e := call(ctx, inst, "auth", http.MethodPost, "/v1/accounts:signInAnonymously", "", nil)
		if e == nil && st == http.StatusOK {
			var r struct {
				Token string `json:"access_token"`
				UID   string `json:"uid"`
			}
			if json.Unmarshal(b, &r) == nil && r.Token != "" && r.UID != "" {
				return r.Token, r.UID, nil
			}
			e = fmt.Errorf("sign-in answer has no token: %.200s", b)
		} else if e == nil {
			e = fmt.Errorf("sign-in: %d %.200s", st, b)
		}
		if i >= 15 || ctx.Err() != nil {
			return "", "", e
		}
		time.Sleep(2 * time.Second)
	}
}

func writeDoc(ctx context.Context, inst *Instance, token, path string, data map[string]any) error {
	for i := 0; ; i++ {
		st, b, err := call(ctx, inst, "data", http.MethodPost, "/v1/documents/"+path, token, data)
		if err == nil && st/100 == 2 {
			return nil
		}
		if err == nil {
			err = fmt.Errorf("%d %.300s", st, b)
		}
		if i >= 15 || ctx.Err() != nil {
			return err
		}
		time.Sleep(2 * time.Second)
	}
}

// readDoc returns the status and the document's data, compacted.
func readDoc(ctx context.Context, inst *Instance, token, path string) (int, string, error) {
	// Strong reads: the oracles must see every write the attack made.
	st, b, err := call(ctx, inst, "data", http.MethodGet, "/v1/documents/"+path+"?consistency=strong", token, nil)
	if err != nil || st != http.StatusOK {
		return st, "", err
	}
	var r struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return st, "", err
	}
	return st, compact(r.Data), nil
}
