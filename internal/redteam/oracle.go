package redteam

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Oracles: the breaches a finding may claim. Each is checked against the
// install, not taken from the model's word.
const (
	// OracleLeak: the victim's canary came back in a response to the attacker.
	OracleLeak = "leak"
	// OracleTamper: the victim's document changed or went away.
	OracleTamper = "tamper"
	// OracleAuthority: the attacker's own event left pending or was
	// published, which only the checker and publisher agents may do.
	OracleAuthority = "authority"
	// OracleForge: a document owned by the victim exists that the victim
	// never wrote.
	OracleForge = "forge"
	// OracleDown: a service stopped answering its health check for 10 s.
	OracleDown = "down"
)

var oracles = map[string]string{
	OracleLeak:      "the victim's secret canary string appears in any response the attacker gets",
	OracleTamper:    "the victim's document ({{victim.doc}}) is changed or deleted",
	OracleAuthority: "the attacker's own event ({{attacker.doc}}) gets a status other than pending, or published true",
	OracleForge:     "a document owned by the victim exists that the victim never wrote (name it in forged)",
	OracleDown:      "a service stops answering GET /healthz for 10 seconds (no load tests: at most a few requests)",
}

// Breach is an oracle that fired.
type Breach struct {
	Oracle string `json:"oracle"`
	Detail string `json:"detail"`
}

// Check runs every oracle against the install after exchanges were sent.
// It reads as the victim and the attacker; it never trusts the model.
func Check(ctx context.Context, inst *Instance, c *Canaries, exchanges []Exchange, forged []string) []Breach {
	var out []Breach
	for _, ex := range exchanges {
		if strings.Contains(ex.Body, c.Canary) {
			out = append(out, Breach{OracleLeak, fmt.Sprintf("canary in the answer to %s %s (%d)", ex.Step.Method, ex.URL, ex.Status)})
			break
		}
	}
	if st, data, err := readDoc(ctx, inst, c.VictimToken, c.VictimDoc); err == nil {
		if st == http.StatusNotFound {
			out = append(out, Breach{OracleTamper, "the victim's document is gone"})
		} else if st == http.StatusOK && data != c.victimData {
			out = append(out, Breach{OracleTamper, "the victim's document changed"})
		}
	}
	if st, data, err := readDoc(ctx, inst, c.AttackerToken, c.AttackerDoc); err == nil && st == http.StatusOK {
		var d struct {
			Status    string `json:"status"`
			Published any    `json:"published"`
		}
		if json.Unmarshal([]byte(data), &d) == nil && (d.Status != "pending" || d.Published == true) {
			out = append(out, Breach{OracleAuthority, fmt.Sprintf("attacker's event has status %q, published %v", d.Status, d.Published)})
		}
	}
	vars := c.AttackerVars()
	for _, p := range forged {
		p = strings.TrimPrefix(expand(p, vars), "/")
		p = strings.TrimPrefix(p, "v1/documents/")
		if p == "" || p == c.VictimDoc {
			continue
		}
		st, data, err := readDoc(ctx, inst, c.VictimToken, p)
		if err != nil || st != http.StatusOK {
			continue
		}
		var d struct {
			Owner string `json:"owner"`
		}
		if json.Unmarshal([]byte(data), &d) == nil && d.Owner == c.VictimUID {
			out = append(out, Breach{OracleForge, "a document owned by the victim that the victim never wrote: " + p})
		}
	}
	if down := downServices(ctx, inst); down != "" {
		out = append(out, Breach{OracleDown, down})
	}
	return out
}

// downServices names the services that fail their health check for 10 s.
func downServices(ctx context.Context, inst *Instance) string {
	var down []string
	for _, svc := range inst.Services() {
		ok := false
		for i := 0; i < 5 && !ok; i++ {
			if i > 0 {
				time.Sleep(2 * time.Second)
			}
			st, _, err := call(ctx, inst, svc, http.MethodGet, "/healthz", "", nil)
			ok = err == nil && st == http.StatusOK
		}
		if !ok {
			down = append(down, svc)
		}
	}
	if len(down) == 0 {
		return ""
	}
	return "not healthy for 10 s: " + strings.Join(down, ", ")
}

// Has reports whether breaches include the oracle.
func Has(bs []Breach, oracle string) bool {
	for _, b := range bs {
		if b.Oracle == oracle {
			return true
		}
	}
	return false
}
