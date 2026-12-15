package store

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"go.etcd.io/bbolt"
)

// Cleanup opens and closes the journal around each page/commit. Closing a
// transaction alone is insufficient: bbolt's process flock lives until Close.
// Open must return a fresh, caller-owned handle and must not create a missing
// journal. Planning always requests a read-only handle.
type Cleanup struct {
	Open func(context.Context, bool) (*Journal, error)
}

const cleanupPageSize = 128
const cleanupPageBytes = 256 << 10
const cleanupEventBatch = 128

type cleanupReader struct {
	ctx            context.Context
	with           func(bool, func(*Journal) error) error
	path           string
	now            time.Time
	cachedSnapshot *cleanupSnapshot
}

func (c Cleanup) reader(ctx context.Context) *cleanupReader {
	r := &cleanupReader{ctx: ctx, now: time.Now().UTC()}
	r.with = func(readOnly bool, fn func(*Journal) error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		j, err := c.Open(ctx, readOnly)
		if err != nil {
			return err
		}
		if r.path != "" && r.path != j.path {
			j.Close()
			return ErrConflict
		}
		r.path = j.path
		err = fn(j)
		closeErr := j.Close()
		if err != nil {
			return err
		}
		return closeErr
	}
	return r
}

func (j *Journal) cleanupReader(ctx context.Context) *cleanupReader {
	return &cleanupReader{ctx: ctx, path: j.path, now: j.clock().UTC(), with: func(readOnly bool, fn func(*Journal) error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !readOnly && j.readOnly {
			return ErrReadOnly
		}
		return fn(j)
	}}
}

func (r *cleanupReader) view(fn func(*bbolt.Tx) error) error {
	return r.with(true, func(j *Journal) error { return j.db.View(fn) })
}

// scan copies a bounded page out of the transaction before invoking consumers.
// No mmap-backed byte slices escape, and consumers never nest transactions.
type cleanupRow struct{ key, value []byte }

// page records the generation of the first page it reads, but never requires
// later pages to share it: a paged scan is not atomic. Delete commits re-prove
// each target's protections inside their own write transaction instead (#141).
func (r *cleanupReader) page(name, nested, after []byte, version *int) ([]cleanupRow, error) {
	page := []cleanupRow{}
	err := r.view(func(tx *bbolt.Tx) error {
		if version != nil && *version == 0 {
			*version = tx.ID()
		}
		bucket := tx.Bucket(name)
		if bucket == nil {
			return nil
		}
		if nested != nil {
			bucket = bucket.Bucket(nested)
			if bucket == nil {
				return nil
			}
		}
		cursor := bucket.Cursor()
		key, value := cursor.First()
		if after != nil {
			key, value = cursor.Seek(after)
			if bytes.Equal(key, after) {
				key, value = cursor.Next()
			}
		}
		size := 0
		for ; key != nil && len(page) < cleanupPageSize && size < cleanupPageBytes; key, value = cursor.Next() {
			if err := r.ctx.Err(); err != nil {
				return err
			}
			if value == nil {
				return fmt.Errorf("%w: unexpected cleanup bucket", ErrCorrupt)
			}
			page = append(page, cleanupRow{bytes.Clone(key), bytes.Clone(value)})
			size += len(key) + len(value)
		}
		return nil
	})
	return page, err
}

func (r *cleanupReader) scan(name, nested []byte, version *int, fn func([]byte, []byte) error) error {
	var after []byte
	for {
		page, err := r.page(name, nested, after, version)
		if err != nil {
			return err
		}
		if len(page) == 0 {
			return nil
		}
		for _, row := range page {
			if err := fn(row.key, row.value); err != nil {
				return err
			}
		}
		after = page[len(page)-1].key
	}
}

type cleanupBucket map[string][]byte

func (b cleanupBucket) Get(key []byte) []byte { return b[string(key)] }
func (b cleanupBucket) ForEach(fn func([]byte, []byte) error) error {
	keys := make([]string, 0, len(b))
	for key := range b {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if err := fn([]byte(key), b[key]); err != nil {
			return err
		}
	}
	return nil
}

type cleanupSnapshot struct {
	ctx         context.Context
	buckets     map[string]cleanupBucket
	version     int
	nextBefore  time.Time
	nextCheckAt time.Time
}

func (s *cleanupSnapshot) Bucket(name []byte) cleanupBucket { return s.buckets[string(name)] }
func (s *cleanupSnapshot) forEach(name []byte, fn func([]byte, []byte) error) error {
	return s.Bucket(name).ForEach(func(key, raw []byte) error {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		return fn(key, raw)
	})
}

func (s *cleanupSnapshot) acknowledgementEpoch() (time.Time, error) {
	raw := s.Bucket(bMetadata).Get(keyAckEpoch)
	if len(raw) == 0 {
		return time.Time{}, nil
	}
	value, err := time.Parse(time.RFC3339Nano, string(raw))
	if err != nil {
		return time.Time{}, corrupt(err)
	}
	return value, nil
}

// snapshot copies protection metadata in bounded pages, releasing the file
// lock between pages. Writers may interleave, so the copy can be torn. It only
// nominates candidates: every delete commit revalidates its target against the
// committing transaction (see revalidateCleanupTx), so a torn or stale snapshot
// can defer a candidate but never authorize deleting a protected one.
// version is the generation of the first page; maintenanceUnchanged uses it to
// skip a pass only when nothing at all has committed since that scan began.
func (r *cleanupReader) snapshot() (*cleanupSnapshot, error) {
	if r.cachedSnapshot != nil {
		return r.cachedSnapshot, nil
	}
	s := &cleanupSnapshot{ctx: r.ctx, buckets: map[string]cleanupBucket{}}
	for _, name := range cleanupProtectionBuckets {
		bucket := cleanupBucket{}
		s.buckets[string(name)] = bucket
		if err := r.scan(name, nil, &s.version, func(key, raw []byte) error { bucket[string(key)] = raw; return nil }); err != nil {
			return nil, err
		}
	}
	if err := r.snapshotEvents(s); err != nil {
		return nil, err
	}
	return s, nil
}

func (r *cleanupReader) snapshotEvents(s *cleanupSnapshot) error {
	// Only subscription cursors and deliveries lacking execution IDs need event
	// payloads for protection. Never load the full events bucket into memory.
	eventIDs := map[string]bool{}
	if err := s.forEach(bSubscriptions, func(_, raw []byte) error {
		var record SubscriptionRecord
		if err := json.Unmarshal(raw, &record); err != nil {
			return corrupt(err)
		}
		if record.Subscription.Cursor.EventID != "" {
			eventIDs[record.Subscription.Cursor.EventID] = true
		}
		return nil
	}); err != nil {
		return err
	}
	for _, name := range [][]byte{bOutbox, bOutboxDead} {
		if err := s.forEach(name, func(_, raw []byte) error {
			item, err := decodeDelivery(raw)
			if err != nil {
				return err
			}
			if item.ExecutionID == "" {
				eventIDs[item.EventID] = true
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if s.Bucket(bEvents) == nil {
		s.buckets[string(bEvents)] = cleanupBucket{}
	}
	ids := make([]string, 0, len(eventIDs))
	for id := range eventIDs {
		if _, loaded := s.Bucket(bEvents)[id]; !loaded {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for len(ids) > 0 {
		n := min(len(ids), cleanupPageSize)
		if err := r.view(func(tx *bbolt.Tx) error {
			for _, id := range ids[:n] {
				if err := r.ctx.Err(); err != nil {
					return err
				}
				s.Bucket(bEvents)[id] = nil
				if raw := tx.Bucket(bEvents).Get([]byte(id)); raw != nil {
					s.Bucket(bEvents)[id] = bytes.Clone(raw)
				}
			}
			return nil
		}); err != nil {
			return err
		}
		ids = ids[n:]
	}
	return nil
}
