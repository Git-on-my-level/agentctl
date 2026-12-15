package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.etcd.io/bbolt"

	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
)

func TestEachExecutionMention(t *testing.T) {
	id := durableTestID(ids.TypeExecution, 4242)
	other := durableTestID(ids.TypeExecution, 4343)
	cases := []struct {
		raw  string
		want []string
	}{
		{`{"parent_execution_id":"` + id + `"}`, []string{id}},
		{`{"supersedes":["` + other + `","` + id + `"]}`, []string{other, id}},
		{"execution:children:parent:" + id + "\x00" + other, []string{id, other}},
		{`{"label":"` + id + `-retry"}`, []string{id}},
		{`{"label":"xx` + id + `"}`, []string{id}},
		{`{"note":"exec-"}`, []string{"exec-"}},
		{`{"none":"executor"}`, nil},
	}
	for _, c := range cases {
		var got []string
		eachExecutionMention([]byte(c.raw), func(m []byte) { got = append(got, string(m)) })
		if strings.Join(got, ",") != strings.Join(c.want, ",") {
			t.Fatalf("%q: got %v want %v", c.raw, got, c.want)
		}
	}
	if hits := recordMentions([]byte("k"), []byte(`"`+id+`"`), map[string]bool{other: true}); len(hits) != 0 {
		t.Fatalf("unrelated mention reported: %v", hits)
	}
}

func seedAcknowledgedOld(t *testing.T, j *Journal, at time.Time, events int) model.Execution {
	t.Helper()
	e := seedTerminalForRetention(t, j, at, contracts.MutationKey{}, events)
	if _, _, err := j.AcknowledgeExecution(context.Background(), e.ID, AcknowledgementResult); err != nil {
		t.Fatal(err)
	}
	return e
}

// unrelatedWriter commits a fresh execution plus progress events per journal
// open, as busy delegate workers do, until stopped.
func unrelatedWriter(t *testing.T, path string, now time.Time, stop <-chan struct{}, commits *atomic.Int64) <-chan error {
	done := make(chan error, 1)
	go func() {
		defer close(done)
		ctx := context.Background()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			j, err := Open(path, Options{LockTimeout: 10 * time.Second})
			if err != nil {
				done <- err
				return
			}
			e, _, err := j.CreateExecution(ctx, sampleExecution(now), contracts.MutationKey{})
			if err == nil {
				for k := 0; k < 3 && err == nil; k++ {
					projection := map[string]any{"writer": i, "step": k}
					var key string
					var canonical []byte
					key, canonical = semanticEvent(t, e.Adapter, projection)
					event := model.Event{ExecutionID: e.ID, Authority: e.Authority, Adapter: e.Adapter, Ordering: model.OrderingObservation, Kind: model.EventProgress, ObservedAt: now, DedupeKey: key, DedupeVersion: 1, Payload: projection}
					_, _, err = j.AppendEvent(ctx, event, canonical)
				}
			}
			j.Close()
			if err != nil {
				done <- err
				return
			}
			commits.Add(4)
			// Busy delegate workers leave short gaps between journal opens.
			time.Sleep(200 * time.Microsecond)
		}
	}()
	return done
}

// #141 acceptance: under a writer committing continuously, the old
// stable-generation proof deferred every pass. Retention must now converge.
func TestRetentionConvergesUnderSustainedUnrelatedWrites(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	const eligible = 12
	old := make([]model.Execution, 0, eligible)
	for i := 0; i < eligible; i++ {
		// Mix single-commit executions with ones that drain over several batches.
		events := 2
		if i%4 == 0 {
			events = cleanupEventBatch + 5
		}
		old = append(old, seedAcknowledgedOld(t, j, now.Add(-72*time.Hour), events))
	}
	unread := seedTerminalForRetention(t, j, now.Add(-72*time.Hour), contracts.MutationKey{})
	path := j.path
	j.Close()

	var commits atomic.Int64
	stop := make(chan struct{})
	writerDone := unrelatedWriter(t, path, now, stop, &commits)
	// Guarantee at least one real concurrent writer commit lands between a read
	// scan and its write commit so contention is exercised deterministically on
	// fast runners without relying on goroutine scheduling luck.
	var interleaved atomic.Bool
	cleanup := Cleanup{Open: func(ctx context.Context, ro bool) (*Journal, error) {
		if !ro && !interleaved.Swap(true) {
			before := commits.Load()
			deadline := time.Now().Add(5 * time.Second)
			for commits.Load() == before && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
		}
		return Open(path, Options{ReadOnly: ro, LockTimeout: 10 * time.Second})
	}}
	cursor := &MaintenanceCursor{}
	total := CleanupProgress{}
	var passes int
	// Wait for the writer to be committing before the first pass.
	for commits.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	advanced := 0
	for passes = 1; passes <= 40 && total.Executions < eligible; passes++ {
		before := commits.Load()
		passCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		progress, err := cleanup.MaintainNext(passCtx, now.Add(-24*time.Hour), cursor)
		cancel()
		if err != nil && !errors.Is(err, ErrBusy) {
			close(stop)
			<-writerDone
			t.Fatalf("pass %d: %v", passes, err)
		}
		if commits.Load() > before {
			advanced++
		}
		total.Batches += progress.Batches
		total.Events += progress.Events
		total.Executions += progress.Executions
		total.Deferred += progress.Deferred
	}
	close(stop)
	if err := <-writerDone; err != nil {
		t.Fatal(err)
	}
	t.Logf("passes=%d passes_with_concurrent_commits=%d writer_commits=%d progress=%+v", passes-1, advanced, commits.Load(), total)
	if total.Executions != eligible || total.Deferred != 0 {
		t.Fatalf("retention did not converge under writes: %+v after %d passes", total, passes-1)
	}
	if advanced == 0 {
		t.Fatal("writer never committed during a pass; the test did not exercise contention")
	}
	read, err := Open(path, Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	for _, e := range old {
		if _, err := read.GetExecution(ctx, e.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("eligible %s retained: %v", e.ID, err)
		}
	}
	if _, err := read.GetExecution(ctx, unread.ID); err != nil {
		t.Fatalf("unreconciled execution deleted: %v", err)
	}
}

func TestManualApplyConvergesUnderSustainedUnrelatedWrites(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	old := []model.Execution{}
	for i := 0; i < 6; i++ {
		old = append(old, seedAcknowledgedOld(t, j, now.Add(-72*time.Hour), 3))
	}
	path := j.path
	j.Close()
	cleanup := cleanupForPath(path)
	options := CleanupOptions{Limit: 4}
	plan, err := cleanup.Plan(ctx, now.Add(-24*time.Hour), options)
	if err != nil || len(plan.Eligible) != 4 || !plan.HasMore {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
	// An unrelated writer commits before every journal open of the apply.
	writes := 0
	cleanup.Open = func(ctx context.Context, ro bool) (*Journal, error) {
		writer, err := Open(path, Options{})
		if err != nil {
			return nil, err
		}
		if _, _, err := writer.CreateExecution(ctx, sampleExecution(now), contracts.MutationKey{}); err != nil {
			t.Fatal(err)
		}
		writer.Close()
		writes++
		return Open(path, Options{ReadOnly: ro})
	}
	applied, err := cleanup.Apply(ctx, plan.Before, plan.PlanDigest, options)
	if err != nil || !applied.Applied {
		t.Fatalf("apply under writes: %+v %v", applied, err)
	}
	if writes < len(plan.Eligible) {
		t.Fatalf("writer interleaved only %d times", writes)
	}
	// A different limit selects a different set and cannot reuse the digest.
	if _, err := cleanupForPath(path).Apply(ctx, plan.Before, plan.PlanDigest, CleanupOptions{}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale digest accepted: %v", err)
	}
	read, err := Open(path, Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	deleted := 0
	for _, e := range old {
		if _, err := read.GetExecution(ctx, e.ID); errors.Is(err, ErrNotFound) {
			deleted++
		}
	}
	if deleted != 4 {
		t.Fatalf("deleted %d, want 4", deleted)
	}
}

// A reference to the target that lands after the scan, in any protection
// source, must be caught by the commit's own transaction.
func TestCleanupCommitRejectsReferencesAddedAfterScan(t *testing.T) {
	ctx := context.Background()
	cases := map[string]func(t *testing.T, w *Journal, target model.Execution){
		"child_parent_link": func(t *testing.T, w *Journal, target model.Execution) {
			child := sampleExecution(target.CreatedAt)
			child.ParentExecutionID = &target.ID
			if _, _, err := w.CreateExecution(ctx, child, contracts.MutationKey{}); err != nil {
				t.Fatal(err)
			}
		},
		"supersession": func(t *testing.T, w *Journal, target model.Execution) {
			next := sampleExecution(target.CreatedAt)
			next.Supersedes = []ids.ExecutionID{target.ID}
			if _, _, err := w.CreateExecution(ctx, next, contracts.MutationKey{}); err != nil {
				t.Fatal(err)
			}
		},
		"request_key_record": func(t *testing.T, w *Journal, target model.Execution) {
			if err := w.update(func(tx *bbolt.Tx) error {
				raw, _ := json.Marshal(mutationRecord{ObjectType: "execution", ObjectID: target.ID.String(), Scope: "execution:create"})
				return tx.Bucket(bIdempotency).Put([]byte("late-request-key"), raw)
			}); err != nil {
				t.Fatal(err)
			}
		},
		"subscription_coordinator": func(t *testing.T, w *Journal, target model.Execution) {
			sub := durableTestSubscription(durableTestID(ids.TypeSubscription, 7001))
			sub.CoordinatorExecutionID = target.ID.String()
			sub.Filter.Kinds = []string{string(model.EventAttention)}
			if _, _, err := w.PutSubscription(ctx, sub); err != nil {
				t.Fatal(err)
			}
		},
		"subscription_cursor": func(t *testing.T, w *Journal, target model.Execution) {
			events, err := w.ListEvents(ctx, target.ID, contracts.EventQuery{})
			if err != nil || len(events) == 0 {
				t.Fatalf("events=%v err=%v", events, err)
			}
			sub := durableTestSubscription(durableTestID(ids.TypeSubscription, 7002))
			sub.Filter.Kinds = []string{string(model.EventAttention)}
			sub.Cursor.EventID = events[0].ID.String()
			if _, _, err := w.PutSubscription(ctx, sub); err != nil {
				t.Fatal(err)
			}
		},
		"outbox_delivery": func(t *testing.T, w *Journal, target model.Execution) {
			sub := durableTestSubscription(durableTestID(ids.TypeSubscription, 7003))
			sub.Filter.Kinds = []string{string(model.EventAttention)}
			if _, _, err := w.PutSubscription(ctx, sub); err != nil {
				t.Fatal(err)
			}
			if _, _, err := w.EnqueueDelivery(ctx, DeliveryRequest{DeliveryID: durableTestID(ids.TypeDelivery, 7004), ExecutionID: target.ID.String(), SubscriptionID: sub.ID, EventID: durableTestID(ids.TypeEvent, 7005), EventDedupeKey: "sha256:" + strings.Repeat("7", 64), Payload: []byte(`{"ok":true}`), CreatedAt: target.CreatedAt, TTL: time.Hour}); err != nil {
				t.Fatal(err)
			}
		},
		"outbox_event_owner": func(t *testing.T, w *Journal, target model.Execution) {
			events, err := w.ListEvents(ctx, target.ID, contracts.EventQuery{})
			if err != nil || len(events) == 0 {
				t.Fatalf("events=%v err=%v", events, err)
			}
			putBareDelivery(t, w, bOutbox, durableTestID(ids.TypeDelivery, 7006), events[0].ID.String(), "", target.CreatedAt)
		},
		"anx_link": func(t *testing.T, w *Journal, target model.Execution) {
			if err := w.ProtectANXRun(ctx, target.ID); err != nil {
				t.Fatal(err)
			}
		},
		"acknowledgement_epoch": func(t *testing.T, w *Journal, target model.Execution) {
			if err := w.update(func(tx *bbolt.Tx) error {
				return tx.Bucket(bMetadata).Put(keyAckEpoch, []byte(target.CreatedAt.Add(-time.Hour).Format(time.RFC3339Nano)))
			}); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, inject := range cases {
		for _, automatic := range []bool{false, true} {
			t.Run(name+map[bool]string{true: "/automatic", false: "/manual"}[automatic], func(t *testing.T) {
				j, _, now := openTestJournal(t)
				target := seedAcknowledgedOld(t, j, now.Add(-72*time.Hour), 2)
				path := j.path
				j.Close()
				var once sync.Once
				cleanup := Cleanup{Open: func(ctx context.Context, ro bool) (*Journal, error) {
					if !ro {
						once.Do(func() {
							w, err := Open(path, Options{})
							if err != nil {
								t.Fatal(err)
							}
							inject(t, w, target)
							w.Close()
						})
					}
					return Open(path, Options{ReadOnly: ro})
				}}
				before := now.Add(-24 * time.Hour)
				if automatic {
					progress, err := cleanup.MaintainNext(ctx, before, &MaintenanceCursor{})
					if err != nil || progress.Batches != 0 || progress.Deferred != 1 {
						t.Fatalf("progress=%+v err=%v", progress, err)
					}
				} else {
					plan, err := cleanupForPath(path).Plan(ctx, before, CleanupOptions{})
					if err != nil || len(plan.Eligible) != 1 {
						t.Fatalf("plan=%+v err=%v", plan, err)
					}
					if _, err := cleanup.Apply(ctx, before, plan.PlanDigest, CleanupOptions{}); !errors.Is(err, ErrConflict) {
						t.Fatalf("late reference accepted: %v", err)
					}
				}
				read, err := Open(path, Options{ReadOnly: true})
				if err != nil {
					t.Fatal(err)
				}
				defer read.Close()
				if _, err := read.GetExecution(ctx, target.ID); err != nil {
					t.Fatalf("target deleted despite late %s: %v", name, err)
				}
				if events, err := read.ListEvents(ctx, target.ID, contracts.EventQuery{}); err != nil || len(events) == 0 {
					t.Fatalf("target events deleted despite late %s: %d %v", name, len(events), err)
				}
			})
		}
	}
}

// A delivery or receipt written after the scan must fail closed the way
// selectCleanup does. A missing event or an orphan receipt is corruption
// rather than permission to erase an execution.
func TestCleanupCommitRejectsCorruptDeliveryState(t *testing.T) {
	ctx := context.Background()
	const (
		missingEvent  = "delivery event missing"
		orphanReceipt = "receipt delivery missing"
	)
	cases := []struct {
		name   string
		marker string
		inject func(t *testing.T, w *Journal, target model.Execution)
	}{
		{
			name:   "outbox_event_missing",
			marker: missingEvent,
			inject: func(t *testing.T, w *Journal, target model.Execution) {
				putBareDelivery(t, w, bOutbox, durableTestID(ids.TypeDelivery, 7311), durableTestID(ids.TypeEvent, 7312), "", target.CreatedAt)
			},
		},
		{
			name:   "dead_letter_event_missing",
			marker: missingEvent,
			inject: func(t *testing.T, w *Journal, target model.Execution) {
				putBareDelivery(t, w, bOutboxDead, durableTestID(ids.TypeDelivery, 7321), durableTestID(ids.TypeEvent, 7322), "", target.CreatedAt)
			},
		},
		{
			name:   "orphan_receipt",
			marker: orphanReceipt,
			inject: func(t *testing.T, w *Journal, _ model.Execution) {
				if err := w.update(func(tx *bbolt.Tx) error {
					receipts, err := ensureJournalBucket(tx, bOutboxReceipts)
					if err != nil {
						return err
					}
					return receipts.Put([]byte(durableTestID(ids.TypeDelivery, 7331)), []byte(`{}`))
				}); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tc := range cases {
		for _, automatic := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{true: "/automatic", false: "/manual"}[automatic], func(t *testing.T) {
				j, _, now := openTestJournal(t)
				target := seedAcknowledgedOld(t, j, now.Add(-72*time.Hour), 2)
				path := j.path
				j.Close()
				var once sync.Once
				cleanup := Cleanup{Open: func(ctx context.Context, ro bool) (*Journal, error) {
					if !ro {
						once.Do(func() {
							w, err := Open(path, Options{})
							if err != nil {
								t.Fatal(err)
							}
							tc.inject(t, w, target)
							w.Close()
						})
					}
					return Open(path, Options{ReadOnly: ro})
				}}
				before := now.Add(-24 * time.Hour)
				if automatic {
					progress, err := cleanup.MaintainNext(ctx, before, &MaintenanceCursor{})
					if !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), tc.marker) || progress.Executions != 0 {
						t.Fatalf("progress=%+v err=%v", progress, err)
					}
				} else {
					plan, err := cleanupForPath(path).Plan(ctx, before, CleanupOptions{})
					if err != nil || len(plan.Eligible) != 1 {
						t.Fatalf("plan=%+v err=%v", plan, err)
					}
					if _, err := cleanup.Apply(ctx, before, plan.PlanDigest, CleanupOptions{}); !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), tc.marker) {
						t.Fatalf("corrupt delivery state accepted: %v", err)
					}
				}
				read, err := Open(path, Options{ReadOnly: true})
				if err != nil {
					t.Fatal(err)
				}
				defer read.Close()
				if _, err := read.GetExecution(ctx, target.ID); err != nil {
					t.Fatalf("target deleted despite %s: %v", tc.name, err)
				}
				if events, err := read.ListEvents(ctx, target.ID, contracts.EventQuery{}); err != nil || len(events) == 0 {
					t.Fatalf("target events deleted despite %s: %d %v", tc.name, len(events), err)
				}
			})
		}
	}
}

// A receipt whose delivery lives only in the dead-letter bucket still names
// that delivery's execution. It must not block cleanup of a different one.
func TestCleanupCommitAllowsReceiptForUnrelatedExecution(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	target := seedAcknowledgedOld(t, j, now.Add(-72*time.Hour), 1)
	deliveryID := durableTestID(ids.TypeDelivery, 7500)
	putBareDelivery(t, j, bOutboxDead, deliveryID, durableTestID(ids.TypeEvent, 7501), durableTestID(ids.TypeExecution, 7502), target.CreatedAt)
	if err := j.update(func(tx *bbolt.Tx) error {
		receipts, err := ensureJournalBucket(tx, bOutboxReceipts)
		if err != nil {
			return err
		}
		return receipts.Put([]byte(deliveryID), []byte(`{}`))
	}); err != nil {
		t.Fatal(err)
	}
	path := j.path
	j.Close()
	before := now.Add(-24 * time.Hour)
	plan, err := cleanupForPath(path).Plan(ctx, before, CleanupOptions{})
	if err != nil || len(plan.Eligible) != 1 || plan.Eligible[0].ExecutionID != target.ID.String() {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
	applied, err := cleanupForPath(path).Apply(ctx, before, plan.PlanDigest, CleanupOptions{})
	if err != nil || !applied.Applied {
		t.Fatalf("apply=%+v err=%v", applied, err)
	}
	read, err := Open(path, Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if _, err := read.GetExecution(ctx, target.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unrelated receipt kept the target: %v", err)
	}
}

func putBareDelivery(t *testing.T, w *Journal, bucket []byte, id, eventID, executionID string, at time.Time) {
	t.Helper()
	item := DeliveryRecord{
		ID: id, ExecutionID: executionID, SubscriptionID: durableTestID(ids.TypeSubscription, 7300),
		EventID: eventID, EventDedupeKey: "sha256:" + strings.Repeat("d", 64),
		CreatedAt: at, State: "pending", Payload: []byte(`{"ok":true}`),
	}
	encoded, err := encodeDelivery(item)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.update(func(tx *bbolt.Tx) error {
		dest, err := ensureJournalBucket(tx, bucket)
		if err != nil {
			return err
		}
		return dest.Put([]byte(item.ID), encoded)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestMaintenanceDrainsFrozenCandidatesAcrossPasses(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	total := cleanupGroupTargets + 5
	for i := 0; i < total; i++ {
		seedAcknowledgedOld(t, j, now.Add(-72*time.Hour), 1)
	}
	path := j.path
	j.Close()
	reads, writes := 0, 0
	passCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cleanup := Cleanup{Open: func(ctx context.Context, ro bool) (*Journal, error) {
		if ro {
			reads++
		} else if writes++; writes == 2 {
			cancel()
		}
		return Open(path, Options{ReadOnly: ro})
	}}
	cursor := &MaintenanceCursor{}
	// The pass is cut short after one group commit: committed work is
	// reported and the rest of the frozen set waits for the next pass.
	progress, err := cleanup.MaintainNext(passCtx, now.Add(-24*time.Hour), cursor)
	if err != nil || progress.Executions != cleanupGroupTargets || progress.Batches != 1 || !progress.HasMore() || len(cursor.pending) != 5 {
		t.Fatalf("progress=%+v more=%v pending=%d err=%v", progress, progress.HasMore(), len(cursor.pending), err)
	}
	readsAfterScan := reads
	progress, err = cleanup.MaintainNext(ctx, now.Add(-24*time.Hour), cursor)
	if err != nil || progress.Executions != 5 || progress.HasMore() || len(cursor.pending) != 0 {
		t.Fatalf("progress=%+v more=%v err=%v", progress, progress.HasMore(), err)
	}
	if reads != readsAfterScan {
		t.Fatalf("frozen set drain rescanned: %d read opens", reads-readsAfterScan)
	}
	if progress, err := cleanup.MaintainNext(ctx, now.Add(-24*time.Hour), cursor); err != nil || progress.Batches != 0 {
		t.Fatalf("empty journal pass: %+v %v", progress, err)
	}
	if reads == readsAfterScan {
		t.Fatal("drained set did not trigger a fresh scan")
	}
}

func TestGroupedCommitIsolatesNewlyProtectedTarget(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	targets := []model.Execution{}
	for i := 0; i < 4; i++ {
		targets = append(targets, seedAcknowledgedOld(t, j, now.Add(-72*time.Hour), 1))
	}
	path := j.path
	j.Close()
	protected := targets[2]
	var once sync.Once
	writes := 0
	cleanup := Cleanup{Open: func(ctx context.Context, ro bool) (*Journal, error) {
		if !ro {
			writes++
			once.Do(func() {
				w, err := Open(path, Options{})
				if err != nil {
					t.Fatal(err)
				}
				child := sampleExecution(now)
				child.ParentExecutionID = &protected.ID
				if _, _, err := w.CreateExecution(ctx, child, contracts.MutationKey{}); err != nil {
					t.Fatal(err)
				}
				w.Close()
			})
		}
		return Open(path, Options{ReadOnly: ro})
	}}
	progress, err := cleanup.MaintainNext(ctx, now.Add(-24*time.Hour), &MaintenanceCursor{})
	if err != nil || progress.Executions != 3 || progress.Deferred != 1 {
		t.Fatalf("progress=%+v err=%v writes=%d", progress, err, writes)
	}
	read, err := Open(path, Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	for _, e := range targets {
		_, err := read.GetExecution(ctx, e.ID)
		if e.ID == protected.ID && err != nil {
			t.Fatalf("newly protected target deleted: %v", err)
		}
		if e.ID != protected.ID && !errors.Is(err, ErrNotFound) {
			t.Fatalf("unprotected target %s retained: %v", e.ID, err)
		}
	}
}

func TestGroupedCommitCountsFirstTargetBytes(t *testing.T) {
	ctx := context.Background()
	seed := func(j *Journal, now time.Time) {
		e := seedTerminalForRetention(t, j, now.Add(-72*time.Hour), contracts.MutationKey{})
		for k := 0; k < 4; k++ {
			projection := map[string]any{"execution_id": e.ID.String(), "part": k, "blob": strings.Repeat("x", 20<<10)}
			key, canonical := semanticEvent(t, e.Adapter, projection)
			event := model.Event{ExecutionID: e.ID, Authority: e.Authority, Adapter: e.Adapter, Ordering: model.OrderingObservation, Kind: model.EventArtifact, ObservedAt: *e.TerminalAt, DedupeKey: key, DedupeVersion: 1, Payload: projection}
			if _, _, err := j.AppendEvent(ctx, event, canonical); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Measure one target's commit bytes, then seed one more target than a
	// group can hold. Leaving the first target's bytes out of the budget would
	// let every follower fit, committing them all in one oversized write.
	probe, _, now := openTestJournal(t)
	seed(probe, now)
	_, probeTargets, err := probe.cleanupReader(ctx).plan(now.Add(-24*time.Hour), CleanupOptions{}, cleanupEventBatch)
	if err != nil || len(probeTargets) != 1 {
		t.Fatalf("probe targets=%d err=%v", len(probeTargets), err)
	}
	item, size := nextItem(&probeTargets[0])
	perGroup := cleanupGroupBytes / size
	if !item.final || perGroup < 2 || perGroup+1 > cleanupGroupTargets {
		t.Fatalf("probe size %d gives %d per group", size, perGroup)
	}
	j, _, now := openTestJournal(t)
	for i := 0; i < perGroup+1; i++ {
		seed(j, now)
	}
	path := j.path
	j.Close()
	writes := 0
	cleanup := Cleanup{Open: func(ctx context.Context, ro bool) (*Journal, error) {
		if !ro {
			writes++
		}
		return Open(path, Options{ReadOnly: ro})
	}}
	options := CleanupOptions{Limit: perGroup + 1}
	plan, err := cleanupForPath(path).Plan(ctx, now.Add(-24*time.Hour), options)
	if err != nil || len(plan.Eligible) != perGroup+1 {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
	if _, err := cleanup.Apply(ctx, plan.Before, plan.PlanDigest, options); err != nil {
		t.Fatal(err)
	}
	if writes != 2 {
		t.Fatalf("%d targets of %d bytes committed in %d writes, want 2", perGroup+1, size, writes)
	}
}

func TestAutomaticPlanKeepsPreparedCandidatesWhenInterrupted(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	for i := 0; i < 3; i++ {
		seedAcknowledgedOld(t, j, now.Add(-72*time.Hour), 1)
	}
	path := j.path
	j.Close()
	budget := -1
	cleanup := Cleanup{Open: func(ctx context.Context, ro bool) (*Journal, error) {
		if budget == 0 {
			return nil, ErrBusy
		}
		if budget > 0 {
			budget--
		}
		return Open(path, Options{ReadOnly: ro})
	}}
	r := cleanup.reader(ctx)
	snapshot, err := r.snapshot()
	if err != nil {
		t.Fatal(err)
	}
	r.cachedSnapshot = snapshot
	budget = 2 // enough journal opens to prepare exactly one candidate
	plan, targets, err := r.plan(now.Add(-24*time.Hour), CleanupOptions{automatic: true, Limit: maintenanceTargets}, cleanupEventBatch)
	if err != nil || len(targets) != 1 || !plan.HasMore || targets[0].witness == nil {
		t.Fatalf("targets=%d more=%v err=%v", len(targets), plan.HasMore, err)
	}
	// Manual plans stay all-or-nothing.
	budget = 2
	if _, _, err := r.plan(now.Add(-24*time.Hour), CleanupOptions{Limit: 8}, cleanupEventBatch); !errors.Is(err, ErrBusy) {
		t.Fatalf("manual plan accepted a partial candidate set: %v", err)
	}
}

func TestMaintenancePacingReportsPlanRemainder(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	for i := 0; i < maintenanceTargets+2; i++ {
		seedAcknowledgedOld(t, j, now.Add(-72*time.Hour), 1)
	}
	path := j.path
	j.Close()
	cursor := &MaintenanceCursor{}
	progress, err := cleanupForPath(path).MaintainNext(ctx, now.Add(-24*time.Hour), cursor)
	if err != nil || progress.Executions != maintenanceTargets || !progress.HasMore() {
		t.Fatalf("first pass: %+v more=%v err=%v", progress, progress.HasMore(), err)
	}
	progress, err = cleanupForPath(path).MaintainNext(ctx, now.Add(-24*time.Hour), cursor)
	if err != nil || progress.Executions != 2 || progress.HasMore() {
		t.Fatalf("second pass: %+v more=%v err=%v", progress, progress.HasMore(), err)
	}
}

func TestAutomaticStaleCandidateIsRetriedOnNextPass(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	target := seedAcknowledgedOld(t, j, now.Add(-72*time.Hour), 1)
	path := j.path
	j.Close()
	r := cleanupForPath(path).reader(ctx)
	snapshot, err := r.snapshot()
	if err != nil {
		t.Fatal(err)
	}
	r.cachedSnapshot = snapshot
	// The execution row changes after the scan read it (still eligible).
	w, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.update(func(tx *bbolt.Tx) error {
		raw := bytes.Clone(tx.Bucket(bExecutions).Get([]byte(target.ID.String())))
		return tx.Bucket(bExecutions).Put([]byte(target.ID.String()), append(raw, ' '))
	}); err != nil {
		t.Fatal(err)
	}
	w.Close()
	plan, targets, err := r.plan(now.Add(-24*time.Hour), CleanupOptions{automatic: true, Limit: maintenanceTargets}, cleanupEventBatch)
	if err != nil || len(targets) != 0 || !plan.HasMore {
		t.Fatalf("stale candidate: targets=%d more=%v err=%v", len(targets), plan.HasMore, err)
	}
	cursor := &MaintenanceCursor{}
	progress, err := cleanupForPath(path).MaintainNext(ctx, now.Add(-24*time.Hour), cursor)
	if err != nil || progress.Executions != 1 {
		t.Fatalf("fresh pass did not delete the changed candidate: %+v %v", progress, err)
	}
}
