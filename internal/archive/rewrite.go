package archive

import (
	"bytes"
	"context"
	"fmt"
	"path"

	"github.com/parquet-go/parquet-go"
)

// RewriteStore is a Store that can delete, which rewriting needs.
// storage.S3 satisfies it.
type RewriteStore interface {
	Store
	Delete(ctx context.Context, key string) error
}

// Rewrite writes seg again without the records drop picks, as the next
// revision, so archived copies of erased events go too (ADR-0014,
// section 4). swap, when set, runs after the new revision is stored and
// before the old one is deleted: the Iceberg table moves its data file
// there. A segment with nothing to drop is left alone and Rewrite returns
// it with false. The new revision keeps the range, even if it is empty, so
// readers see no gap.
func Rewrite(ctx context.Context, st RewriteStore, seg Segment, drop func(Record) bool,
	swap func(ctx context.Context, old, next Segment) error) (Segment, bool, error) {
	raw, err := st.Get(ctx, seg.Key)
	if err != nil {
		return seg, false, fmt.Errorf("get %s: %w", seg.Key, err)
	}
	recs, err := parquet.Read[Record](bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return seg, false, fmt.Errorf("read %s: %w", seg.Key, err)
	}
	keep := recs[:0]
	for _, r := range recs {
		if !drop(r) {
			keep = append(keep, r)
		}
	}
	if len(keep) == len(recs) {
		return seg, false, nil
	}
	var b bytes.Buffer
	w := parquet.NewGenericWriter[Record](&b, parquet.Compression(&parquet.Zstd))
	if _, err := w.Write(keep); err != nil {
		return seg, false, err
	}
	if err := w.Close(); err != nil {
		return seg, false, err
	}
	next := Segment{Key: revisionKey(seg, seg.Rev+1), First: seg.First, Last: seg.Last, Rev: seg.Rev + 1}
	if err := st.Put(ctx, next.Key, bytes.NewReader(b.Bytes()), int64(b.Len()), "application/vnd.apache.parquet"); err != nil {
		return seg, false, fmt.Errorf("put %s: %w", next.Key, err)
	}
	if swap != nil {
		if err := swap(ctx, seg, next); err != nil {
			return next, true, fmt.Errorf("swap %s: %w", seg.Key, err)
		}
	}
	if err := st.Delete(ctx, seg.Key); err != nil {
		return next, true, fmt.Errorf("delete %s: %w", seg.Key, err)
	}
	return next, true, nil
}

// RewriteStream rewrites every segment of stream that holds a record drop
// picks and returns how many records went. Segments past upTo, the last
// sequence that can hold one, are not read.
func RewriteStream(ctx context.Context, st RewriteStore, prefix, stream string, upTo uint64, drop func(Record) bool,
	swap func(ctx context.Context, old, next Segment) error) (int, error) {
	segs, err := Segments(ctx, st, prefix, stream)
	if err != nil {
		return 0, err
	}
	if err := dropOldRevisions(ctx, st, prefix, stream, segs, swap); err != nil {
		return 0, err
	}
	n := 0
	counting := func(r Record) bool {
		if drop(r) {
			n++
			return true
		}
		return false
	}
	for _, s := range segs {
		if s.First > upTo {
			break
		}
		if _, _, err := Rewrite(ctx, st, s, counting, swap); err != nil {
			return n, err
		}
	}
	return n, nil
}

// dropOldRevisions finishes rewrites a crash cut short: a range with a
// lower revision still stored gets swap again and the old object deleted.
func dropOldRevisions(ctx context.Context, st RewriteStore, prefix, stream string, current []Segment,
	swap func(ctx context.Context, old, next Segment) error) error {
	keys, err := st.List(ctx, path.Join(prefix, stream)+"/")
	if err != nil {
		return err
	}
	top := map[[2]uint64]Segment{}
	for _, s := range current {
		top[[2]uint64{s.First, s.Last}] = s
	}
	for _, k := range keys {
		s, ok := parseKey(k)
		if !ok {
			continue
		}
		cur := top[[2]uint64{s.First, s.Last}]
		if s.Rev >= cur.Rev {
			continue
		}
		if swap != nil {
			if err := swap(ctx, s, cur); err != nil {
				return fmt.Errorf("swap %s: %w", s.Key, err)
			}
		}
		if err := st.Delete(ctx, s.Key); err != nil {
			return fmt.Errorf("delete %s: %w", s.Key, err)
		}
	}
	return nil
}
