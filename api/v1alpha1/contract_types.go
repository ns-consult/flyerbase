package v1alpha1

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Contract declares one data product once: its schema, storage, events,
// the surfaces that serve it and its governance. The small resources
// underneath (collection types, indexes, vector specs, rules files) are
// generated from it by internal/contract and stay inspectable. See
// docs/architecture/agents.md section 8 and docs/contracts.md.
type Contract struct {
	TypeMeta `json:",inline"`
	Metadata ObjectMeta   `json:"metadata"`
	Spec     ContractSpec `json:"spec"`
}

// ContractSpec is what a data product is.
type ContractSpec struct {
	// Owner is the team or person accountable for the product.
	Owner string `json:"owner"`
	// Schema is the JSON Schema of the product's documents.
	Schema *ContractSchema `json:"schema,omitempty"`
	// Storage is where the documents live.
	Storage ContractStorage `json:"storage"`
	// Events is how long the product's history is kept and replayable.
	Events ContractEvents `json:"events,omitempty"`
	// Serving turns on the surfaces that serve the product.
	Serving ContractServing `json:"serving,omitempty"`
	// Governance names the rules and audit requirements.
	Governance ContractGovernance `json:"governance,omitempty"`
	// Metadata is stamped on the product's events for policy-aware delivery.
	Metadata ContractMetadata `json:"metadata,omitempty"`
	// Share lists the project envs the product is shared with (federation,
	// a later phase). Declared now so contracts need no rewrite then.
	Share []ContractShare `json:"share,omitempty"`
}

// ContractSchema points at a JSON Schema file next to the manifest.
type ContractSchema struct {
	Ref string `json:"ref"`
	// Compatibility is the change a new schema version may make:
	// backward (default), forward, full or none.
	Compatibility string `json:"compatibility,omitempty"`
}

// ContractStorage is the collection and its indexes.
type ContractStorage struct {
	// Collection is a top-level collection.
	Collection string `json:"collection"`
	// EntityType is the Cedar entity type of its documents. A collection
	// with no entity type is closed to the Data API.
	EntityType string `json:"entityType,omitempty"`
	// Indexes are composite indexes, each a list of fields; a field may
	// end in " desc".
	Indexes [][]string `json:"indexes,omitempty"`
}

// ContractEvents is the product's history.
type ContractEvents struct {
	Replay    bool   `json:"replay,omitempty"`
	Retention string `json:"retention,omitempty"`
}

// ContractServing turns surfaces on.
type ContractServing struct {
	// API serves the documents through the Data API.
	API bool `json:"api,omitempty"`
	// Realtime serves listeners.
	Realtime bool `json:"realtime,omitempty"`
	// MCP serves the platform data tools over MCP.
	MCP bool `json:"mcp,omitempty"`
	// Analytics writes the history to the object store archive.
	Analytics bool `json:"analytics,omitempty"`
	// Search keeps a vector index for POST /v1/search.
	Search *ContractSearch `json:"search,omitempty"`
}

// ContractSearch is a vector index over some text fields.
type ContractSearch struct {
	Fields     []string `json:"fields"`
	Model      string   `json:"model"`
	Dimensions int      `json:"dimensions"`
}

// ContractGovernance is the product's rules and audit requirements.
type ContractGovernance struct {
	// Rules is a Cedar policy file next to the manifest.
	Rules   string `json:"rules,omitempty"`
	Lineage string `json:"lineage,omitempty"`
	Audit   string `json:"audit,omitempty"`
}

// ContractMetadata classifies the product.
type ContractMetadata struct {
	// Sensitivity is public, internal, confidential or restricted.
	Sensitivity string   `json:"sensitivity,omitempty"`
	Purpose     []string `json:"purpose,omitempty"`
	Context     string   `json:"context,omitempty"`
}

// ContractShare names a project env the product is shared with.
type ContractShare struct {
	Project string `json:"project"`
	Env     string `json:"env"`
}

var (
	contractName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	collectionID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)
	entityType   = regexp.MustCompile(`^[A-Z][A-Za-z0-9_]*$`)
	fieldPath    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)*$`)
	purposeID    = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
)

// LoadContract reads a Contract manifest (YAML or JSON).
func LoadContract(file string) (*Contract, error) {
	var c Contract
	if err := load(file, "Contract", &c); err != nil {
		return nil, err
	}
	return &c, c.Validate()
}

// Validate checks a contract on its own. Files it names and conflicts
// between contracts are checked by internal/contract.
func (c *Contract) Validate() error {
	var errs []string
	add := func(f string, a ...any) { errs = append(errs, fmt.Sprintf(f, a...)) }
	s := &c.Spec
	if !contractName.MatchString(c.Metadata.Name) {
		add("metadata.name %q must be a DNS label", c.Metadata.Name)
	}
	if strings.TrimSpace(s.Owner) == "" {
		add("spec.owner is required")
	}
	if s.Schema != nil {
		if s.Schema.Ref == "" {
			add("spec.schema.ref is required")
		}
		switch s.Schema.Compatibility {
		case "", "backward", "forward", "full", "none":
		default:
			add("spec.schema.compatibility must be backward, forward, full or none")
		}
	}
	if !collectionID.MatchString(s.Storage.Collection) {
		add("spec.storage.collection %q must be one collection id", s.Storage.Collection)
	}
	if s.Storage.EntityType != "" && !entityType.MatchString(s.Storage.EntityType) {
		add("spec.storage.entityType %q must be a Cedar type name, such as Ticket", s.Storage.EntityType)
	}
	if (s.Serving.API || s.Serving.Realtime || s.Serving.MCP || s.Serving.Search != nil) && s.Storage.EntityType == "" {
		add("spec.storage.entityType is required to serve the collection")
	}
	for i, ix := range s.Storage.Indexes {
		if len(ix) < 2 {
			add("spec.storage.indexes[%d] needs at least two fields", i)
		}
		for _, f := range ix {
			name, dir, _ := strings.Cut(strings.TrimSpace(f), " ")
			if !fieldPath.MatchString(name) || (dir != "" && dir != "asc" && dir != "desc") {
				add("spec.storage.indexes[%d]: %q must be a field, optionally followed by asc or desc", i, f)
			}
		}
	}
	if s.Events.Retention != "" {
		if _, err := ParseRetention(s.Events.Retention); err != nil {
			add("spec.events.retention: %v", err)
		}
	}
	if q := s.Serving.Search; q != nil {
		if len(q.Fields) == 0 {
			add("spec.serving.search.fields needs at least one field")
		}
		for _, f := range q.Fields {
			if !fieldPath.MatchString(f) {
				add("spec.serving.search.fields: %q is not a field path", f)
			}
		}
		if q.Model == "" {
			add("spec.serving.search.model is required")
		}
		if q.Dimensions < 1 || q.Dimensions > 16000 {
			add("spec.serving.search.dimensions must be between 1 and 16000")
		}
	}
	for _, r := range []struct{ name, v string }{{"lineage", s.Governance.Lineage}, {"audit", s.Governance.Audit}} {
		switch r.v {
		case "", "required", "optional":
		default:
			add("spec.governance.%s must be required or optional", r.name)
		}
	}
	switch s.Metadata.Sensitivity {
	case "", "public", "internal", "confidential", "restricted":
	default:
		add("spec.metadata.sensitivity must be public, internal, confidential or restricted")
	}
	for _, p := range s.Metadata.Purpose {
		if !purposeID.MatchString(p) {
			add("spec.metadata.purpose: %q must be lower case letters, digits and -", p)
		}
	}
	for i, sh := range s.Share {
		if sh.Project == "" || sh.Env == "" {
			add("spec.share[%d] needs a project and an env", i)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w: contract %s: %s", ErrInvalid, c.Metadata.Name, strings.Join(errs, "; "))
	}
	return nil
}

// ParseRetention reads a retention such as 90d, 12h or 2160h.
func ParseRetention(s string) (time.Duration, error) {
	if d, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.Atoi(d)
		if err != nil || n < 1 {
			return 0, fmt.Errorf("%q: want a positive number of days, such as 90d", s)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%q: want a positive duration, such as 90d or 12h", s)
	}
	return d, nil
}
