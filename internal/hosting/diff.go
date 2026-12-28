package hosting

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"

	"github.com/nats-io/nats.go/jetstream"
)

var releasePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Changes is what a deploy would change on a channel. Paths and rules are in
// lists that are empty, never nil, when there are none.
type Changes struct {
	Site    string `json:"site"`
	Channel string `json:"channel"`
	// Release is what the channel serves now, and empty if it serves nothing.
	Release string `json:"release,omitempty"`
	// To is the stored release that the channel is compared with, and empty for
	// a deploy.
	To string `json:"to,omitempty"`
	// New, Changed and Gone are URL paths in the order of their bytes.
	New     []string `json:"new"`
	Changed []string `json:"changed"`
	Gone    []string `json:"gone"`
	// Rules names the parts of the config that differ, such as redirects.
	Rules     []string `json:"rules"`
	Unchanged int      `json:"unchanged"`
}

// None says whether the deploy or the move would leave everything as it is.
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
	now, release := &Manifest{}, ""
	switch cur, err := e.Current(ctx, site, channel); {
	case errors.Is(err, ErrNotFound), errors.Is(err, jetstream.ErrStreamNotFound):
	case err != nil:
		return nil, err
	default:
		release = cur.Release
		if now, err = e.Manifest(ctx, site, release); err != nil {
			return nil, err
		}
	}
	c, err := now.changes(m)
	if err != nil {
		return nil, err
	}
	c.Site, c.Channel, c.Release = site, channel, release
	return c, nil
}

// CompareStored says what pointing channel at a stored release would change;
// empty means the one that Rollback would go back to. It only reads. A channel
// that serves nothing, also for want of a stream, is ErrNotFound.
func (e Env) CompareStored(ctx context.Context, site, channel, release string) (*Changes, error) {
	if err := ValidName("site", site); err != nil {
		return nil, err
	}
	if err := ValidName("channel", channel); err != nil {
		return nil, err
	}
	cur, err := e.Current(ctx, site, channel)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return nil, noChannel(site, channel)
	}
	if err != nil {
		return nil, err
	}
	if release == "" {
		if release, err = cur.earlier(); err != nil {
			return nil, err
		}
	}
	// An id is part of a key in the object store, so one with a / in it could
	// lead to what isn't this site's.
	if !releasePattern.MatchString(release) {
		return nil, fmt.Errorf("%w: release %q of %s", ErrNotFound, release, site)
	}
	then, err := e.Manifest(ctx, site, release)
	if err != nil {
		return nil, err
	}
	now := then
	if release != cur.Release {
		if now, err = e.Manifest(ctx, site, cur.Release); err != nil {
			return nil, err
		}
	}
	c, err := now.changes(then)
	if err != nil {
		return nil, err
	}
	c.Site, c.Channel, c.Release, c.To = site, channel, cur.Release, release
	return c, nil
}

// changes says what is different if to takes the place of m.
func (m *Manifest) changes(to *Manifest) (*Changes, error) {
	c := &Changes{New: []string{}, Changed: []string{}, Gone: []string{}}
	for _, p := range slices.Sorted(maps.Keys(to.Files)) {
		switch f, ok := m.Files[p]; {
		case !ok:
			c.New = append(c.New, p)
		case f != to.Files[p]:
			c.Changed = append(c.Changed, p)
		default:
			c.Unchanged++
		}
	}
	for _, p := range slices.Sorted(maps.Keys(m.Files)) {
		if _, ok := to.Files[p]; !ok {
			c.Gone = append(c.Gone, p)
		}
	}
	var err error
	if c.Rules, err = m.Config.differs(to.Config); err != nil {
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
