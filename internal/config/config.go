// Package config is the Config API's flag sets (issue #143), the
// counterpart of Firebase Remote Config. A flag set is a flagd flag
// definition document: flags with variants, a default variant and optional
// JSON Logic targeting, which flagd evaluates and clients read through
// OpenFeature SDKs.
//
// Each publish is a revision: a dev.flyerbase.config.v1.updated event on
// the env's config stream, one subject per set, carrying the whole set, so
// the subject's last message is the current set and earlier ones are its
// history. Functions and agents react to the events like any other.
package config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// History is how many revisions of each set the stream keeps.
const History = 100

// jetstreamWait bounds each read while listing history.
const jetstreamWait = 5 * time.Second

var (
	setPattern  = regexp.MustCompile(`^[a-z0-9]([a-z0-9_-]*[a-z0-9])?$`)
	flagPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
)

// ErrInvalid wraps every reason a flag set is refused.
var ErrInvalid = errors.New("invalid flag set")

// ErrNotFound is returned for a set or revision that was never published.
var ErrNotFound = errors.New("flag set not found")

// ErrConflict is returned when another publish landed first.
var ErrConflict = errors.New("flag set changed concurrently; read it again")

// Flag is one flagd flag. Targeting is JSON Logic, kept as written.
type Flag struct {
	State          string                     `json:"state"`
	Variants       map[string]json.RawMessage `json:"variants"`
	DefaultVariant string                     `json:"defaultVariant,omitempty"`
	Targeting      json.RawMessage            `json:"targeting,omitempty"`
	Metadata       map[string]any             `json:"metadata,omitempty"`
}

// FlagSet is a flagd flag definition document.
type FlagSet struct {
	Schema     string                     `json:"$schema,omitempty"`
	Flags      map[string]Flag            `json:"flags"`
	Evaluators map[string]json.RawMessage `json:"$evaluators,omitempty"`
	Metadata   map[string]any             `json:"metadata,omitempty"`
}

// Parse reads and checks a flag set.
func Parse(raw []byte) (*FlagSet, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var fs FlagSet
	if err := dec.Decode(&fs); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if len(fs.Flags) == 0 {
		return nil, fmt.Errorf("%w: no flags", ErrInvalid)
	}
	for _, key := range slices.Sorted(maps.Keys(fs.Flags)) {
		f := fs.Flags[key]
		if !flagPattern.MatchString(key) {
			return nil, fmt.Errorf("%w: flag key %q", ErrInvalid, key)
		}
		if f.State != "ENABLED" && f.State != "DISABLED" {
			return nil, fmt.Errorf("%w: flag %s: state must be ENABLED or DISABLED", ErrInvalid, key)
		}
		if len(f.Variants) == 0 {
			return nil, fmt.Errorf("%w: flag %s has no variants", ErrInvalid, key)
		}
		if _, ok := f.Variants[f.DefaultVariant]; f.DefaultVariant != "" && !ok {
			return nil, fmt.Errorf("%w: flag %s: defaultVariant %q is not a variant", ErrInvalid, key, f.DefaultVariant)
		}
		if len(f.Targeting) > 0 && !json.Valid(f.Targeting) {
			return nil, fmt.Errorf("%w: flag %s: targeting is not JSON", ErrInvalid, key)
		}
	}
	return &fs, nil
}

// Canonical is the set as compact JSON with sorted keys, the form that is
// hashed and published.
func (fs *FlagSet) Canonical() []byte {
	raw, _ := json.Marshal(fs) // maps marshal with sorted keys
	var v any
	_ = json.Unmarshal(raw, &v)
	out, _ := json.Marshal(v) // re-sorts keys inside RawMessage values
	return out
}

// Revision is a content hash of the set.
func (fs *FlagSet) Revision() string {
	sum := sha256.Sum256(fs.Canonical())
	return hex.EncodeToString(sum[:6])
}

// Changed lists the flag keys whose definition differs between a and b,
// sorted. A change to $evaluators adds "$evaluators", and to the set's
// metadata "metadata", since targeting may refer to either.
func Changed(a, b *FlagSet) []string {
	if a == nil {
		a = &FlagSet{}
	}
	var out []string
	keys := map[string]bool{}
	for k := range a.Flags {
		keys[k] = true
	}
	for k := range b.Flags {
		keys[k] = true
	}
	for k := range keys {
		fa, okA := a.Flags[k]
		fb, okB := b.Flags[k]
		if okA != okB || !sameJSON(fa, fb) {
			out = append(out, k)
		}
	}
	if !sameJSON(a.Evaluators, b.Evaluators) {
		out = append(out, "$evaluators")
	}
	if !sameJSON(a.Metadata, b.Metadata) {
		out = append(out, "metadata")
	}
	slices.Sort(out)
	return out
}

func sameJSON(a, b any) bool {
	return bytes.Equal(canonical(a), canonical(b))
}

func canonical(v any) []byte {
	raw, _ := json.Marshal(v)
	var x any
	_ = json.Unmarshal(raw, &x)
	out, _ := json.Marshal(x)
	return out
}

// Updated is the data of a config.v1.updated event.
type Updated struct {
	Set              string          `json:"set"`
	Revision         string          `json:"revision"`
	PreviousRevision string          `json:"previousRevision,omitempty"`
	Changed          []string        `json:"changed"`
	Flags            json.RawMessage `json:"flags"`
	// RolledBackTo is set when the publish restored an earlier revision.
	RolledBackTo string `json:"rolledBackTo,omitempty"`
}

// Env is one project env's flag sets.
type Env struct {
	JS           jetstream.JetStream
	Project, Env string
	Replicas     int
}

// ValidSet checks a flag set name.
func ValidSet(name string) error {
	if !setPattern.MatchString(name) || len(name) > 100 {
		return fmt.Errorf("flag set name %q: use lower case letters, digits, - and _", name)
	}
	return nil
}

// Stream is the stream name.
func (e Env) Stream() string { return subject.EnvStream(e.Project, e.Env, "CONFIG") }

// Subject is where a set's revisions are published; a trigger filters on it.
func (e Env) Subject(set string) string {
	return fmt.Sprintf("%s.%s.%s.config.%s", subject.Root, e.Project, e.Env, set)
}

// StreamConfig keeps History revisions per set.
func (e Env) StreamConfig() jetstream.StreamConfig {
	return jetstream.StreamConfig{
		Name:              e.Stream(),
		Subjects:          []string{e.Subject("*")},
		Storage:           jetstream.FileStorage,
		Replicas:          max(e.Replicas, 1),
		MaxMsgsPerSubject: History,
	}
}

// Ensure creates or updates the stream.
func (e Env) Ensure(ctx context.Context) error {
	_, err := e.JS.CreateOrUpdateStream(ctx, e.StreamConfig())
	return err
}

// Create creates the stream if it is missing and leaves an existing one as
// it is, so a tool doesn't change the replicas the services chose.
func (e Env) Create(ctx context.Context) error {
	_, err := e.JS.CreateStream(ctx, e.StreamConfig())
	if errors.Is(err, jetstream.ErrStreamNameAlreadyInUse) {
		return nil
	}
	return err
}

// Revision is one published revision of a set.
type Revision struct {
	Updated
	Sequence uint64 `json:"sequence"`
	Event    *event.Event
}

// Current is the set's latest revision.
func (e Env) Current(ctx context.Context, set string) (*Revision, error) {
	if err := ValidSet(set); err != nil {
		return nil, err
	}
	st, err := e.JS.Stream(ctx, e.Stream())
	if err != nil {
		return nil, err
	}
	m, err := st.GetLastMsgForSubject(ctx, e.Subject(set))
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return decode(m.Data, m.Sequence)
}

func decode(data []byte, seq uint64) (*Revision, error) {
	var ev event.Event
	if err := json.Unmarshal(data, &ev); err != nil {
		return nil, err
	}
	r := &Revision{Sequence: seq, Event: &ev}
	if err := json.Unmarshal(ev.Data, &r.Updated); err != nil {
		return nil, err
	}
	return r, nil
}

// History lists the set's kept revisions, oldest first.
func (e Env) History(ctx context.Context, set string) ([]Revision, error) {
	cur, err := e.Current(ctx, set)
	if err != nil {
		return nil, err
	}
	c, err := e.JS.OrderedConsumer(ctx, e.Stream(), jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{e.Subject(set)}, DeliverPolicy: jetstream.DeliverAllPolicy})
	if err != nil {
		return nil, err
	}
	var out []Revision
	for {
		m, err := c.Next(jetstream.FetchMaxWait(jetstreamWait))
		if err != nil {
			return nil, err
		}
		md, err := m.Metadata()
		if err != nil {
			return nil, err
		}
		r, err := decode(m.Data(), md.Sequence.Stream)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
		if md.Sequence.Stream >= cur.Sequence {
			return out, nil
		}
	}
}

// Publish makes raw the set's current revision. It returns nil and no error
// when raw is the current revision already. o is who published it.
func (e Env) Publish(ctx context.Context, set string, raw []byte, o event.Origin) (*Revision, error) {
	fs, err := Parse(raw)
	if err != nil {
		return nil, err
	}
	return e.publish(ctx, set, fs, o, "")
}

// Rollback republishes revision as a new revision of set.
func (e Env) Rollback(ctx context.Context, set, revision string, o event.Origin) (*Revision, error) {
	hist, err := e.History(ctx, set)
	if err != nil {
		return nil, err
	}
	for i := len(hist) - 1; i >= 0; i-- {
		if hist[i].Revision == revision {
			fs, err := Parse(hist[i].Flags)
			if err != nil {
				return nil, err
			}
			return e.publish(ctx, set, fs, o, revision)
		}
	}
	return nil, fmt.Errorf("%w: revision %s of %s", ErrNotFound, revision, set)
}

func (e Env) publish(ctx context.Context, set string, fs *FlagSet, o event.Origin, rollback string) (*Revision, error) {
	if err := ValidSet(set); err != nil {
		return nil, err
	}
	cur, err := e.Current(ctx, set)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	var prev *FlagSet
	var lastSeq uint64
	u := Updated{Set: set, Revision: fs.Revision(), Flags: fs.Canonical(), RolledBackTo: rollback}
	if cur != nil {
		if cur.Revision == u.Revision {
			return nil, nil
		}
		if prev, err = Parse(cur.Flags); err != nil {
			return nil, err
		}
		u.PreviousRevision, lastSeq = cur.Revision, cur.Sequence
	}
	u.Changed = Changed(prev, fs)
	ev, err := event.New(event.ConfigUpdated, "config/"+set, o, u)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(ev)
	if err != nil {
		return nil, err
	}
	m := nats.NewMsg(e.Subject(set))
	m.Data = body
	m.Header.Set(nats.MsgIdHdr, ev.ID)
	m.Header.Set(jetstream.ExpectedLastSubjSeqHeader, strconv.FormatUint(lastSeq, 10))
	ack, err := e.JS.PublishMsg(ctx, m)
	var apiErr *jetstream.APIError
	if errors.As(err, &apiErr) && (apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence ||
		apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequenceConstant || apiErr.ErrorCode == 10164) {
		return nil, ErrConflict
	}
	if err != nil {
		return nil, err
	}
	return &Revision{Updated: u, Sequence: ack.Sequence, Event: ev}, nil
}
