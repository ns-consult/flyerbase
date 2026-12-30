package auth

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// Agent is an agent the Auth API will issue tokens to. Until the Agent
// resource and its controller exist (docs/architecture/agents.md section 7),
// agents are listed in the Auth API's config file.
type Agent struct {
	// Name is the token's sub, e.g. "flyer-extractor".
	Name string `json:"name"`
	// Revision is the agent revision (model, prompt and tools pinned)
	// carried as agent_revision.
	Revision string `json:"revision"`
	// Workload is the sub of the workload token the agent authenticates
	// with, e.g. system:serviceaccount:flyers:extractor.
	Workload string `json:"workload"`
	// Scopes is the agent's own grant. Every token it gets is narrowed to
	// a subset of it.
	Scopes []string `json:"scopes"`
	// Roles are the agent's own roles, as seen by rules.
	Roles []string `json:"roles,omitempty"`
	// Triggers are the event types the agent may act on by event
	// delegation. Empty means it may not.
	Triggers []string `json:"triggers,omitempty"`
}

// Workload is a non-agent service (a function, a backend) that may get a
// workload token.
type Workload struct {
	Name     string   `json:"name"`
	Workload string   `json:"workload"`
	Roles    []string `json:"roles,omitempty"`
}

// Config is the Auth API's JSON config file.
type Config struct {
	Upstreams []Upstream `json:"upstreams"`
	Agents    []Agent    `json:"agents,omitempty"`
	Workloads []Workload `json:"workloads,omitempty"`
	// Deployers are the credentials of CI jobs that can deploy and nothing else.
	Deployers []Deployer `json:"deployers,omitempty"`
	// Clients are the agents people may sign in to act for themselves,
	// on their own machines and subscriptions.
	Clients []Client          `json:"clients,omitempty"`
	Hooks   map[string]string `json:"hooks,omitempty"`
	// MaxHops limits how deep a delegation chain may go. Default 4.
	MaxHops int `json:"maxHops,omitempty"`
	// EventStreams are the streams event delegation may look events up
	// in, such as FB_DEMO_DEV_STORAGE.
	EventStreams []string `json:"eventStreams,omitempty"`
	// MaxEventAge bounds how old a triggering event may be, as a Go
	// duration. Default 168h, so replays of the last week still work.
	MaxEventAge string `json:"maxEventAge,omitempty"`
	// NoAnonymous turns anonymous sign-in off.
	NoAnonymous bool `json:"noAnonymous,omitempty"`
	// Passwords, if set, lets people sign in with an address and a password.
	Passwords *PasswordConfig `json:"passwords,omitempty"`
	// EmailLinks, if set, lets people sign in with a link sent by email.
	EmailLinks *EmailLinkConfig `json:"emailLinks,omitempty"`
	// Phones, if set, lets people sign in with a code sent by text message.
	Phones *PhoneConfig `json:"phones,omitempty"`
}

// LoadConfig reads a config file.
func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for _, u := range c.Upstreams {
		if u.PreserveSubject && u.Kind != KindUser {
			return nil, fmt.Errorf("%s: upstream %q: preserveSubject is only for kind %q", path, u.Issuer, KindUser)
		}
		if u.Federation != nil {
			if u.Kind != KindUser {
				return nil, fmt.Errorf("%s: upstream %q: federation is only for kind %q", path, u.Issuer, KindUser)
			}
			if err := u.Federation.check(strings.HasPrefix(u.Issuer, FirebaseIssuer(""))); err != nil {
				return nil, fmt.Errorf("%s: upstream %q: %w", path, u.Issuer, err)
			}
		}
		if u.SignInProvider != "" && u.Kind != KindUser {
			return nil, fmt.Errorf("%s: upstream %q: signInProvider is only for kind %q", path, u.Issuer, KindUser)
		}
	}
	if c.Passwords != nil {
		if err := c.Passwords.check(c.Upstreams); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	if c.EmailLinks != nil {
		if err := c.EmailLinks.check(); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	if c.Phones != nil {
		if err := c.Phones.check(); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	seen := map[string]bool{}
	for _, a := range c.Agents {
		if a.Name == "" || a.Workload == "" || seen[a.Workload] {
			return nil, fmt.Errorf("%s: agent %q needs a name and a unique workload", path, a.Name)
		}
		seen[a.Workload] = true
	}
	for _, w := range c.Workloads {
		if w.Name == "" || w.Workload == "" || seen[w.Workload] {
			return nil, fmt.Errorf("%s: workload %q needs a name and a unique workload", path, w.Name)
		}
		seen[w.Workload] = true
	}
	if err := checkDeployers(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	names := map[string]bool{}
	for _, cl := range c.Clients {
		if !clientName.MatchString(cl.Name) || names[cl.Name] {
			return nil, fmt.Errorf("%s: client %q needs a unique name of lowercase letters, digits and -", path, cl.Name)
		}
		names[cl.Name] = true
	}
	return &c, nil
}

func (c *Config) agentFor(workload string) *Agent {
	for i := range c.Agents {
		if c.Agents[i].Workload == workload {
			return &c.Agents[i]
		}
	}
	return nil
}

func (c *Config) workloadFor(workload string) *Workload {
	for i := range c.Workloads {
		if c.Workloads[i].Workload == workload {
			return &c.Workloads[i]
		}
	}
	return nil
}
