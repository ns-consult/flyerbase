package archive

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// Positions is where the durable consumers of a stream stood, stored beside
// its segments: a restored stream has lost them with the old one.
type Positions struct {
	Time time.Time `json:"time"`
	// LastSeq is the stream's last sequence then, which can be past the
	// last archived event.
	LastSeq   uint64             `json:"lastSeq"`
	Consumers []ConsumerPosition `json:"consumers"`
}

// ConsumerPosition is one durable consumer. Every event up to AckFloor was
// handled.
type ConsumerPosition struct {
	Config   jetstream.ConsumerConfig `json:"config"`
	AckFloor uint64                   `json:"ackFloor"`
}

func positionsKey(prefix, stream string) string {
	return path.Join(prefix, stream, "consumers.json")
}

// positionsWriter stores a stream's positions when they have changed.
type positionsWriter struct{ last []byte }

func (w *positionsWriter) save(ctx context.Context, st Store, prefix string, s jetstream.Stream) error {
	info, err := s.Info(ctx)
	if err != nil {
		return err
	}
	p := Positions{LastSeq: info.State.LastSeq, Consumers: []ConsumerPosition{}}
	cl := s.ListConsumers(ctx)
	for ci := range cl.Info() {
		// The ones that acknowledge everything up to an event at once build
		// a copy of the documents (the projection, the vector index), and
		// build it again from the start of a restored log.
		if ci.Config.Durable == "" || ci.Config.AckPolicy != jetstream.AckExplicitPolicy {
			continue
		}
		p.Consumers = append(p.Consumers, ConsumerPosition{Config: ci.Config, AckFloor: ci.AckFloor.Stream})
	}
	if err := cl.Err(); err != nil {
		return fmt.Errorf("list consumers: %w", err)
	}
	slices.SortFunc(p.Consumers, func(a, b ConsumerPosition) int {
		return strings.Compare(a.Config.Durable, b.Config.Durable)
	})
	same, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if bytes.Equal(same, w.last) {
		return nil
	}
	p.Time = time.Now().UTC()
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	key := positionsKey(prefix, info.Config.Name)
	if err := st.Put(ctx, key, bytes.NewReader(b), int64(len(b)), "application/json"); err != nil {
		return fmt.Errorf("put %s: %w", key, err)
	}
	w.last = same
	return nil
}

// ReadPositions returns the stored positions of a stream, and false if there
// are none (an archive from before they were stored).
func ReadPositions(ctx context.Context, st Store, prefix, stream string) (Positions, bool, error) {
	key := positionsKey(prefix, stream)
	keys, err := st.List(ctx, key)
	if err != nil {
		return Positions{}, false, err
	}
	if !slices.Contains(keys, key) {
		return Positions{}, false, nil
	}
	b, err := st.Get(ctx, key)
	if err != nil {
		return Positions{}, false, fmt.Errorf("get %s: %w", key, err)
	}
	var p Positions
	if err := json.Unmarshal(b, &p); err != nil {
		return Positions{}, false, fmt.Errorf("read %s: %w", key, err)
	}
	return p, true, nil
}
