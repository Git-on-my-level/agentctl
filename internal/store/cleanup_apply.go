package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/diagnostic"
	"go.etcd.io/bbolt"
)

// CleanupProgress describes durable progress, including when cancellation,
// contention or a changed protection graph interrupts a multi-commit apply.
type CleanupProgress struct {
	Batches    int `json:"batches"`
	Events     int `json:"events"`
	Executions int `json:"executions"`
	// Deferred counts automatic candidates dropped because they acquired a
	// protection (or changed) after planning; nothing of theirs was deleted.
	Deferred int `json:"deferred,omitempty"`
	more     bool
}

// HasMore reports that automatic retention stopped at its time budget with
// candidates left, so the caller may schedule the next pass sooner.
func (p CleanupProgress) HasMore() bool { return p.more }

type CleanupInterrupted struct {
	Progress CleanupProgress
	Err      error
}

func (e *CleanupInterrupted) Error() string {
	return fmt.Sprintf("cleanup stopped after %d committed batches (%d executions, %d events); re-plan before retrying: %v", e.Progress.Batches, e.Progress.Executions, e.Progress.Events, e.Err)
}
func (e *CleanupInterrupted) Unwrap() error { return e.Err }

// ApplyCleanup retains the caller-owned handle; CLI paths use Cleanup.Apply
// to release bbolt file locks between every commit.
func (j *Journal) ApplyCleanup(ctx context.Context, before time.Time, digest string, options CleanupOptions) (CleanupPlan, error) {
	if j.readOnly {
		return CleanupPlan{}, ErrReadOnly
	}
	return j.cleanupReader(ctx).apply(before, digest, options)
}

// Apply validates the reviewed batch, then commits bounded prefixes. Errors
// after any commit report CleanupInterrupted and require a fresh plan.
func (c Cleanup) Apply(ctx context.Context, before time.Time, digest string, options CleanupOptions) (CleanupPlan, error) {
	return c.reader(ctx).apply(before, digest, options)
}

func (r *cleanupReader) apply(before time.Time, digest string, options CleanupOptions) (CleanupPlan, error) {
	if digest == "" {
		return CleanupPlan{}, fmt.Errorf("%w: cleanup plan digest is required", ErrConflict)
	}
	plan, targets, err := r.plan(before, options, cleanupEventBatch)
	if err != nil {
		return plan, err
	}
	if plan.PlanDigest != digest {
		return plan, fmt.Errorf("%w: cleanup plan changed; reviewed %s, current %s", ErrConflict, digest, plan.PlanDigest)
	}
	progress, _, err := r.remove(options, targetPointers(targets), removeBudget{})
	if err != nil {
		return plan, &CleanupInterrupted{progress, err}
	}
	plan.Applied = true
	return plan, nil
}

// Maintain performs at most one small event batch per cycle. Unlike manual
// cleanup it requires a real acknowledgement even for pre-tracking terminals.
// Event-heavy executions drain over successive cycles without losing their
// outcome, terminal event, acknowledgement or identity in between.
func (c Cleanup) Maintain(ctx context.Context, before time.Time) (CleanupProgress, error) {
	r := c.reader(ctx)
	options := CleanupOptions{automatic: true}
	_, targets, err := r.plan(before, options, cleanupEventBatch)
	if err != nil {
		return CleanupProgress{}, err
	}
	progress, _, err := r.remove(options, targetPointers(targets), removeBudget{maxBatches: 1})
	return progress, err
}

// removeBudget bounds one remove call. Zero values mean unbounded.
// skipConflicts lets automatic retention drop a candidate that acquired a
// protection since planning and continue with the rest of the frozen set.
type removeBudget struct {
	maxBatches    int
	deadline      time.Time
	skipConflicts bool
}

func targetPointers(targets []cleanupTarget) []*cleanupTarget {
	result := make([]*cleanupTarget, len(targets))
	for i := range targets {
		result[i] = &targets[i]
	}
	return result
}

// Small complete targets share one commit, so the in-transaction revalidation
// scan, journal open and fsync are paid once per group. A group stays within
// these bounds; a target that needs several commits always commits alone.
const (
	cleanupGroupTargets = 16
	cleanupGroupEvents  = 4 * cleanupEventBatch
	cleanupGroupBytes   = 4 * cleanupPageBytes
	cleanupGroupRecords = 4 * cleanupPageSize
)

type cleanupItem struct {
	target *cleanupTarget
	events []cleanupEvent
	final  bool
}

// nextItem returns the bounded batch the target's next commit removes.
func nextItem(target *cleanupTarget) (cleanupItem, int) {
	events := target.events
	n := min(len(events), cleanupEventBatch)
	size := 0
	for i, event := range events[:n] {
		size += len(event.raw) + len(event.dedupeRaw)
		if size > cleanupPageBytes && i > 0 {
			n = i
			break
		}
	}
	// Terminal and high-watermark anchors commit with the identity, never
	// in an intermediate prefix split by the byte budget.
	if target.complete && n < len(events) && n > len(events)-target.anchorCount {
		n = len(events) - target.anchorCount
		if n == 0 {
			n = len(events)
		}
	}
	size = 0
	for _, event := range events[:n] {
		size += len(event.raw) + len(event.dedupeRaw)
	}
	return cleanupItem{target: target, events: events[:n], final: target.complete && n == len(events)}, size
}

// remove commits bounded batches. Each commit revalidates its targets inside
// the write transaction (revalidateCleanupTx), so unrelated concurrent writers
// do not invalidate it; only a change that touches a target or names it does.
// It returns the targets not yet finished, with consumed events trimmed.
func (r *cleanupReader) remove(options CleanupOptions, targets []*cleanupTarget, budget removeBudget) (progress CleanupProgress, remaining []*cleanupTarget, err error) {
	pause := time.Millisecond
	singles := 0
	for len(targets) > 0 {
		if err := r.ctx.Err(); err != nil {
			return progress, targets, err
		}
		if budget.maxBatches > 0 && progress.Batches >= budget.maxBatches {
			return progress, targets, nil
		}
		if !budget.deadline.IsZero() && !time.Now().Before(budget.deadline) {
			return progress, targets, nil
		}
		if progress.Batches > 0 || progress.Deferred > 0 {
			// Give blocked journal users a scheduling opportunity after Close:
			// at least as long as the last commit held the writer lock.
			select {
			case <-r.ctx.Done():
				return progress, targets, r.ctx.Err()
			case <-time.After(pause):
			}
			if !budget.deadline.IsZero() && !time.Now().Before(budget.deadline) {
				return progress, targets, nil
			}
		}
		first, firstSize := nextItem(targets[0])
		items := []cleanupItem{first}
		// A target with many metadata records is deferred, never committed
		// with an unbounded final transaction.
		if first.final && len(first.target.rawRecords) > cleanupPageSize {
			err = fmt.Errorf("%w: execution has too many cleanup metadata records", ErrConflict)
		} else {
			if singles == 0 && first.final && budget.maxBatches == 0 {
				events, bytes, records := len(first.events), firstSize, len(first.target.rawRecords)
				for _, target := range targets[1:] {
					item, size := nextItem(target)
					if len(items) == cleanupGroupTargets || !item.final || len(item.target.rawRecords) > cleanupPageSize ||
						events+len(item.events) > cleanupGroupEvents || bytes+size > cleanupGroupBytes || records+len(item.target.rawRecords) > cleanupGroupRecords {
						break
					}
					items = append(items, item)
					events, bytes, records = events+len(item.events), bytes+size, records+len(item.target.rawRecords)
				}
			}
			started := time.Now()
			err = r.commitItems(options, items)
			pause = max(time.Millisecond, time.Since(started))
		}
		if err != nil && len(items) > 1 && errors.Is(err, ErrConflict) {
			// Retry the group one target at a time to isolate the conflict.
			singles = len(items)
			continue
		}
		if singles > 0 {
			singles--
		}
		if err != nil {
			if budget.skipConflicts && errors.Is(err, ErrConflict) {
				progress.Deferred++
				targets = targets[1:]
				continue
			}
			return progress, targets, err
		}
		progress.Batches++
		for _, item := range items {
			progress.Events += len(item.events)
			item.target.events = item.target.events[len(item.events):]
			if item.final {
				progress.Executions++
			}
		}
		if len(items) > 1 || first.final || (!first.target.complete && len(first.target.events) == 0) {
			targets = targets[len(items):]
		}
	}
	return progress, targets, nil
}

func (r *cleanupReader) commitItems(options CleanupOptions, items []cleanupItem) error {
	return r.with(false, func(j *Journal) error {
		finals := false
		for _, item := range items {
			if item.final {
				finals = true
				break
			}
		}
		var outputs *diagnostic.Outputs
		if finals {
			// Serialize cache inspection/removal across this short commit only,
			// preserving journal -> outputs lock order and deleting files only
			// after bbolt commits durably.
			var err error
			outputs, err = diagnostic.OpenOutputs(filepath.Dir(j.path), true)
			if err != nil {
				return err
			}
			defer outputs.Close()
		}
		if err := j.update(func(tx *bbolt.Tx) error {
			if err := r.ctx.Err(); err != nil {
				return err
			}
			targets := make([]*cleanupTarget, 0, len(items))
			for _, item := range items {
				if err := checkCleanupItemTx(tx, item); err != nil {
					return err
				}
				targets = append(targets, item.target)
			}
			// The targets' own records are unchanged; now prove nothing else
			// acquired a reference to them, in this same transaction.
			if err := revalidateCleanupTx(tx, targets, r.now, options); err != nil {
				return err
			}
			if outputs != nil {
				for _, item := range items {
					if !item.final {
						continue
					}
					target := item.target
					currentFile, err := outputs.Inspect(target.ExecutionID, target.outputRef)
					if err != nil {
						return err
					}
					if (currentFile == nil) != (target.DiagnosticFile == nil) || (currentFile != nil && *currentFile != *target.DiagnosticFile) {
						return fmt.Errorf("%w: diagnostic file changed; review a new cleanup plan", ErrConflict)
					}
				}
			}
			for _, item := range items {
				if err := deleteCleanupItemTx(tx, item); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		if outputs != nil {
			for _, item := range items {
				if item.final && item.target.DiagnosticFile != nil {
					if err := outputs.Remove(*item.target.DiagnosticFile); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
}

func checkCleanupItemTx(tx *bbolt.Tx, item cleanupItem) error {
	target, events, n := item.target, item.events, len(item.events)
	for _, record := range target.rawRecords {
		var raw []byte
		if bucket := tx.Bucket(record.bucket); bucket != nil {
			raw = bucket.Get(record.key)
		}
		if !bytes.Equal(raw, record.raw) {
			return fmt.Errorf("%w: cleanup metadata changed", ErrConflict)
		}
	}
	nested := tx.Bucket(bEventsByExecution).Bucket([]byte(target.ExecutionID))
	if nested != nil {
		_, latestID := nested.Cursor().Last()
		if string(latestID) != target.lastEventID {
			return fmt.Errorf("%w: cleanup high watermark changed", ErrConflict)
		}
	}
	if item.final && nested != nil {
		count := 0
		cursor := nested.Cursor()
		for key, _ := cursor.First(); key != nil && count <= n; key, _ = cursor.Next() {
			count++
		}
		if count != n {
			return fmt.Errorf("%w: cleanup event index changed", ErrConflict)
		}
	}
	for _, event := range events {
		if nested == nil || !bytes.Equal(nested.Get(event.sequence), []byte(event.id)) {
			return fmt.Errorf("%w: cleanup event index changed", ErrConflict)
		}
		if !bytes.Equal(tx.Bucket(bEvents).Get([]byte(event.id)), event.raw) || !bytes.Equal(tx.Bucket(bDedupe).Get([]byte(event.dedupeKey)), event.dedupeRaw) {
			return fmt.Errorf("%w: cleanup event changed", ErrConflict)
		}
	}
	return nil
}

func deleteCleanupItemTx(tx *bbolt.Tx, item cleanupItem) error {
	target := item.target
	for _, event := range item.events {
		if err := tx.Bucket(bEvents).Delete([]byte(event.id)); err != nil {
			return err
		}
		if err := tx.Bucket(bDedupe).Delete([]byte(event.dedupeKey)); err != nil {
			return err
		}
		nested := tx.Bucket(bEventsByExecution).Bucket([]byte(target.ExecutionID))
		if nested == nil {
			return ErrCorrupt
		}
		if err := nested.Delete(event.sequence); err != nil {
			return err
		}
	}
	if !item.final {
		return nil
	}
	if tx.Bucket(bEventsByExecution).Bucket([]byte(target.ExecutionID)) != nil {
		if err := tx.Bucket(bEventsByExecution).DeleteBucket([]byte(target.ExecutionID)); err != nil {
			return err
		}
	}
	for _, record := range target.rawRecords {
		if bucket := tx.Bucket(record.bucket); bucket != nil {
			var err error
			if record.replacement != nil {
				err = bucket.Put(record.key, record.replacement)
			} else {
				err = bucket.Delete(record.key)
			}
			if err != nil {
				return err
			}
			if bytes.Equal(record.bucket, bIdempotency) {
				if err := noteChildrenIndexMutation(tx, record.key); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

var _ error = (*CleanupInterrupted)(nil)
