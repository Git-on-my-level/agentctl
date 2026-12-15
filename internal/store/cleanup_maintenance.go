package store

import (
	"context"
	"errors"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/ids"
)

// MaintenanceCursor is owned by one supervisor (not shared concurrently). It
// retains copied metadata, page bookmarks and a frozen candidate set, never an
// open DB or transaction. Cancellation resumes at the last completed page.
// Writers may commit between pages: the scan only nominates candidates, and
// every delete commit re-proves its target in its own transaction (#141).
type MaintenanceCursor struct {
	snapshot  *cleanupSnapshot
	bucket    int
	after     []byte
	path      string
	completed maintenanceCompletion
	pending   []*cleanupTarget
	pendingAt pendingKey
	// planMore records that the last plan left eligible candidates beyond the
	// frozen set (oversized deferrals excluded), so pacing stays fast.
	planMore bool
}

type pendingKey struct {
	before time.Time
	links  string
	path   string
}

var cleanupProtectionBuckets = [][]byte{bMetadata, bExecutions, bSubscriptions, bOutbox, bOutboxDead, bOutboxReceipts, bAcknowledgements, bIdempotency, bANXRunLinks}

// maintenanceTargets bounds one frozen candidate set; maintenanceCommitBudget
// bounds the commit phase of one pass. Each commit still holds the writer lock
// for one bounded batch, and the loop pauses at least as long between commits.
const (
	maintenanceTargets      = 64
	maintenanceCommitBudget = 10 * time.Second
)

// MaintainNext resumes a protection scan, plans a bounded candidate set, then
// commits batches until the set is drained or the pass budget is spent. A
// candidate that acquired a protection is dropped (progress.Deferred), never
// deleted. Busy/deadline errors preserve completed pages and pending targets.
func (c Cleanup) MaintainNext(ctx context.Context, before time.Time, cursor *MaintenanceCursor, links ...ids.ExecutionID) (progress CleanupProgress, err error) {
	if before.IsZero() {
		return progress, errors.New("cleanup cutoff is required")
	}
	if cursor == nil {
		cursor = &MaintenanceCursor{}
	}
	r := c.reader(ctx)
	options := CleanupOptions{automatic: true, ANXRunLinks: links, Limit: maintenanceTargets}
	key := pendingKey{before: before, links: maintenanceLinksKey(links), path: cursor.path}
	if len(cursor.pending) > 0 {
		// The cutoff only moves forward, so frozen candidates stay old enough;
		// a link or path change discards them and replans.
		if key.links != cursor.pendingAt.links || before.Before(cursor.pendingAt.before) {
			cursor.pending = nil
		} else {
			r.path = cursor.pendingAt.path
			progress, err = c.drain(r, options, cursor, progress)
			if len(cursor.pending) == 0 {
				// An interrupted planning pass may have kept its snapshot; the
				// next pass rescans instead of replanning from it.
				cursor.snapshot, cursor.bucket, cursor.after = nil, 0, nil
			}
			return progress, err
		}
	}
	defer func() {
		if err == nil || (!errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) && !errors.Is(err, ErrBusy)) {
			completed := cursor.completed
			if err == nil && cursor.snapshot != nil {
				completed = maintenanceCompletion{version: cursor.snapshot.version, path: cursor.path, links: maintenanceLinksKey(links), nextBefore: cursor.snapshot.nextBefore, nextCheckAt: cursor.snapshot.nextCheckAt}
			}
			if err != nil {
				completed = maintenanceCompletion{}
			}
			pending, pendingAt, planMore := cursor.pending, cursor.pendingAt, cursor.planMore
			*cursor = MaintenanceCursor{completed: completed, pending: pending, pendingAt: pendingAt, planMore: planMore}
		}
	}()
	r.path = cursor.path
	if cursor.snapshot == nil && cursor.completed.version != 0 {
		r.path = cursor.completed.path
		skip, checkErr := r.maintenanceUnchanged(cursor.completed, before, links)
		if checkErr != nil {
			return progress, checkErr
		}
		if skip {
			return progress, nil
		}
	}
	defer func() {
		if cursor.snapshot != nil {
			cursor.path = r.path
		}
	}()
	if cursor.snapshot == nil {
		cursor.snapshot = &cleanupSnapshot{buckets: map[string]cleanupBucket{}}
	}
	s := cursor.snapshot
	s.ctx = ctx
	for cursor.bucket < len(cleanupProtectionBuckets) {
		name := cleanupProtectionBuckets[cursor.bucket]
		if s.Bucket(name) == nil {
			s.buckets[string(name)] = cleanupBucket{}
		}
		page, e := r.page(name, nil, cursor.after, &s.version)
		if e != nil {
			return progress, e
		}
		if len(page) == 0 {
			cursor.bucket++
			cursor.after = nil
			continue
		}
		for _, row := range page {
			s.Bucket(name)[string(row.key)] = row.value
		}
		cursor.after = page[len(page)-1].key
	}
	// Resolve only cursor/delivery event references, in bounded pages.
	if err = r.snapshotEvents(s); err != nil {
		return progress, err
	}
	r.cachedSnapshot = s
	plan, targets, err := r.plan(before, options, cleanupEventBatch)
	if err != nil {
		return progress, err
	}
	cursor.pending = targetPointers(targets)
	cursor.planMore = plan.HasMore
	key.path = r.path
	cursor.pendingAt = key
	return c.drain(r, options, cursor, progress)
}

func (c Cleanup) drain(r *cleanupReader, options CleanupOptions, cursor *MaintenanceCursor, progress CleanupProgress) (CleanupProgress, error) {
	budget := removeBudget{deadline: time.Now().Add(maintenanceCommitBudget), skipConflicts: true}
	if deadline, ok := r.ctx.Deadline(); ok && deadline.Before(budget.deadline) {
		budget.deadline = deadline
	}
	committed, remaining, err := r.remove(options, cursor.pending, budget)
	cursor.pending = remaining
	progress.Batches += committed.Batches
	progress.Events += committed.Events
	progress.Executions += committed.Executions
	progress.Deferred += committed.Deferred
	progress.more = len(remaining) > 0 || cursor.planMore
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.Is(err, ErrBusy) {
		// Committed batches are durable; the rest of the set resumes next pass.
		if progress.Batches > 0 {
			return progress, nil
		}
		return progress, err
	}
	if err != nil {
		cursor.pending = nil
	}
	return progress, err
}
