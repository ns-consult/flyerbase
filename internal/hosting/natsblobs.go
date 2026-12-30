package hosting

import (
	"context"
	"errors"
	"io"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// NATSBlobs keeps releases in an object store of the environment's own NATS
// account, for small sites without a bucket. They count for the size of its
// event log.
type NATSBlobs struct{ Store jetstream.ObjectStore }

// NewNATSBlobs opens the environment's store, which it makes if there is none.
func NewNATSBlobs(ctx context.Context, js jetstream.JetStream, project, env string, replicas int) (NATSBlobs, error) {
	s, err := js.CreateOrUpdateObjectStore(ctx, jetstream.ObjectStoreConfig{
		Bucket: subject.EnvStream(project, env, "SITES"), Replicas: max(replicas, 1), Storage: jetstream.FileStorage,
		Description: "Files of Hosting releases",
	})
	return NATSBlobs{s}, err
}

// Put implements Blobs.
func (b NATSBlobs) Put(ctx context.Context, key string, body io.Reader, _ int64, contentType string) error {
	if storage.IsOnlyNew(ctx) {
		// Two at the same moment may both get through. A key names its
		// content, so they store the same.
		if _, _, err := b.Head(ctx, key); err == nil {
			return storage.ErrTaken
		} else if !errors.Is(err, storage.ErrNotFound) {
			return err
		}
	}
	_, err := b.Store.Put(ctx, jetstream.ObjectMeta{Name: key, Metadata: map[string]string{"content-type": contentType}}, body)
	return err
}

// Head implements Blobs.
func (b NATSBlobs) Head(ctx context.Context, key string) (int64, string, error) {
	info, err := b.Store.GetInfo(ctx, key)
	if err != nil {
		return 0, "", notFound(err)
	}
	return int64(info.Size), info.Metadata["content-type"], nil //nolint:gosec // at most MaxFile
}

// Get implements Blobs.
func (b NATSBlobs) Get(ctx context.Context, key string) ([]byte, error) {
	raw, err := b.Store.GetBytes(ctx, key)
	return raw, notFound(err)
}

func notFound(err error) error {
	if errors.Is(err, jetstream.ErrObjectNotFound) {
		return storage.ErrNotFound
	}
	return err
}
