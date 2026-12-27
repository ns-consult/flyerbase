package hosting

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/nats-io/nats.go/jetstream"
)

// Changes is what a deploy would change on a channel. Paths and rules are in
// lists that are empty, never nil, when there are none.
type Changes struct {
	Site    string `json:"site"`
	Channel string `json:"channel"`
	// Release is what the channel serves now, and empty if it serves nothing.
	Release string `json:"release,omitempty"`
	// New, Changed and Gone are URL paths in the order of their bytes.
	New     []string `json:"new"`
	Changed []string `json:"changed"`
	Gone    []string `json:"gone"`
	// Rules names the parts of the config that differ, such as redirects.
	Rules     []string `json:"rules"`
	Unchanged int      `json:"unchanged"`
}

// None says whether the deploy would leave everything as it is.
func (c *Changes) None() bool {
	return len(c.New)+len(c.Changed)+len(c.Gone)+len(c.Rules) == 0
}

// Compare says what a deploy of m to channel would change, and refuses what
// Upload and Release would. It only reads. A channel that serves nothing, also
// for want of a stream, has no files and no rules.
func (e Env) Compare(ctx context.Context, site, channel string, m *Manifest) (*Changes, error) {
	if err := ValidName("site", site); err != nil {
		return nil, err
	}
	if _, err := m.Config.compile(); err != nil {
		return nil, err
	}
	if err := ValidName("channel", channel); err != nil {
		return nil, err
	}
	c := &Changes{Site: site, Channel: channel, New: []string{}, Changed: []string{}, Gone: []string{}}
	now := &Manifest{}
	switch cur, err := e.Current(ctx, site, channel); {
	case errors.Is(err, ErrNotFound), errors.Is(err, jetstream.ErrStreamNotFound):
	case err != nil:
		return nil, err
	default:
		c.Release = cur.Release
		if now, err = e.Manifest(ctx, site, cur.Release); err != nil {
			return nil, err
		}
	}
	for _, p := range slices.Sorted(maps.Keys(m.Files)) {
		switch f, ok := now.Files[p]; {
		case !ok:
			c.New = append(c.New, p)
		case f != m.Files[p]:
			c.Changed = append(c.Changed, p)
		default:
			c.Unchanged++
		}
	}
	for _, p := range slices.Sorted(maps.Keys(now.Files)) {
		if _, ok := m.Files[p]; !ok {
			c.Gone = append(c.Gone, p)
		}
	}
	var err error
	if c.Rules, err = now.Config.differs(m.Config); err != nil {
		return nil, err
	}
	return c, nil
}

// differs names the keys of the config that aren't the same in other:
// redirects, rewrites and headers in this order, then any others by name. It
// goes by the config as a release stores it, where an empty list is left out,
// so a setting that Config gets later is compared too.
func (c *Config) differs(other *Config) ([]string, error) {
	var parts [2]map[string]json.RawMessage
	for i, c := range []*Config{c, other} {
		raw, err := json.Marshal(c)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &parts[i]); err != nil {
			return nil, err
		}
	}
	names := []string{"redirects", "rewrites", "headers"}
	both := maps.Clone(parts[0])
	if both == nil {
		both = map[string]json.RawMessage{}
	}
	maps.Copy(both, parts[1])
	for _, k := range slices.Sorted(maps.Keys(both)) {
		if !slices.Contains(names, k) {
			names = append(names, k)
		}
	}
	return slices.DeleteFunc(names, func(k string) bool { return bytes.Equal(parts[0][k], parts[1][k]) }), nil
}
