package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/callback"
	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/testutil"
	"go.etcd.io/bbolt"
)

type sequenceGenerator struct{ next map[ids.Type]uint64 }

func (g *sequenceGenerator) New(typ ids.Type) (ids.ID, error) {
	value := g.next[typ]
	g.next[typ] = value + 1
	return ids.FromPayload(typ, value)
}

func openTestJournal(t *testing.T) (*Journal, *sequenceGenerator, time.Time) {
	t.Helper()
	generator := &sequenceGenerator{next: map[ids.Type]uint64{ids.TypeHost: 100, ids.TypeExecution: 200, ids.TypeEvent: 300}}
	now := time.Date(2026, 8, 10, 18, 0, 0, 0, time.UTC)
	path := filepath.Join(testutil.TempDir(t), "state", "journal.db")
	journal, err := Open(path, Options{Generator: generator, Clock: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = journal.Close() })
	return journal, generator, now
}

func TestOpenClassifiesLockTimeoutAsBusy(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "state", "journal.db")
	first, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if _, err := Open(path, Options{LockTimeout: 20 * time.Millisecond}); !errors.Is(err, ErrBusy) {
		t.Fatalf("second open error=%v, want ErrBusy", err)
	}
}

func sampleExecution(now time.Time) model.Execution {
	return model.Execution{Authority: model.AuthorityNative, Adapter: "codex", Mode: model.ModeDirect, Acquisition: model.AcquisitionLaunched, State: model.StateRunning, Liveness: model.LivenessAlive, SourceBindings: []model.SourceBinding{}, Capabilities: model.CapabilitySnapshot{NegotiatedAt: now, AdapterVersion: "0.1.0", Items: []model.CapabilityItem{}}, Supersedes: []ids.ExecutionID{}, Observation: model.Observation{Source: model.ObservationNativeStream, Integrity: model.IntegrityVerified, ObservedAt: now}}
}
func hash(ch byte) string { return "sha256:" + strings.Repeat(string(ch), 64) }

func semanticEvent(t *testing.T, adapterName string, projection any) (string, []byte) {
	t.Helper()
	key, canonical, err := callback.SemanticDedupeKey(adapterName, 1, projection)
	if err != nil {
		t.Fatal(err)
	}
	return key, canonical
}

func TestReviewRecoveryLegacyJournalReader(t *testing.T) {
	ctx := context.Background()
	journal, _, now := openTestJournal(t)
	row := sampleExecution(now)
	row.Adapter, row.State, row.Liveness = "opencode", model.StateFailed, model.LivenessExited
	row.TerminalAt = &now
	row.OpenCodeRecovery = &model.OpenCodeRecovery{
		Kind: model.OpenCodeReview, Attempt: 1, NotBefore: now, ExpiresAt: now.Add(time.Minute),
	}
	row, _, err := journal.CreateExecution(ctx, row, contracts.MutationKey{Scope: "execution:create", Key: "review", InputDigest: hash('a')})
	if err != nil {
		t.Fatal(err)
	}
	for _, closed := range []bool{false, true} {
		if closed {
			row.OpenCodeRecovery.Claimed, row.OpenCodeRecovery.Closed = true, true
			row, err = journal.UpdateExecution(ctx, row, row.Revision)
			if err != nil {
				t.Fatal(err)
			}
		}
		err = journal.db.View(func(tx *bbolt.Tx) error {
			raw := tx.Bucket(bExecutions).Get([]byte(row.ID.String()))
			// Older readers decode directly into Execution and ignore extra fields.
			var legacy model.Execution
			if err := json.Unmarshal(raw, &legacy); err != nil {
				return err
			}
			if legacy.OpenCodeRecovery != nil {
				t.Errorf("legacy reader saw recovery policy %q", legacy.OpenCodeRecovery.Kind)
			}
			return legacy.Validate()
		})
		if err != nil {
			t.Fatal(err)
		}
		rows, err := journal.ListExecutions(ctx, false)
		if err != nil || len(rows) != 1 || rows[0].OpenCodeRecovery == nil || *rows[0].OpenCodeRecovery != *row.OpenCodeRecovery {
			t.Fatalf("review schedule did not round-trip: %v", err)
		}
	}
	cutoff := now.Add(time.Hour)
	opts := CleanupOptions{IncludeUnreconciled: true}
	plan, err := journal.PlanCleanup(ctx, cutoff, opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := journal.ApplyCleanup(ctx, cutoff, plan.PlanDigest, opts); err != nil {
		t.Fatal(err)
	}
	if err := journal.db.View(func(tx *bbolt.Tx) error {
		if tx.Bucket(bIdempotency).Get([]byte(reviewRecoveryScope+"\x00"+row.ID.String())) != nil {
			t.Fatal("review recovery record retained after cleanup")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestExecutionCRUDIdempotencyAndCAS(t *testing.T) {
	ctx := context.Background()
	journal, _, now := openTestJournal(t)
	created, reused, err := journal.CreateExecution(ctx, sampleExecution(now), contracts.MutationKey{Scope: "execution:create", Key: "parent/operation", InputDigest: hash('a')})
	if err != nil {
		t.Fatal(err)
	}
	if reused || created.Revision != 1 || created.ID.IsZero() || created.OriginHostID.IsZero() {
		t.Fatalf("created=%#v reused=%v", created, reused)
	}
	again, reused, err := journal.CreateExecution(ctx, sampleExecution(now), contracts.MutationKey{Scope: "execution:create", Key: "parent/operation", InputDigest: hash('a')})
	if err != nil || !reused || again.ID != created.ID {
		t.Fatalf("again=%#v reused=%v err=%v", again, reused, err)
	}
	if _, _, err := journal.CreateExecution(ctx, sampleExecution(now), contracts.MutationKey{Scope: "execution:create", Key: "parent/operation", InputDigest: hash('b')}); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflicting idempotency err=%v", err)
	}
	created.State = model.StateWaiting
	updated, err := journal.UpdateExecution(ctx, created, 1)
	if err != nil || updated.Revision != 2 {
		t.Fatalf("updated=%#v err=%v", updated, err)
	}
	if _, err := journal.UpdateExecution(ctx, updated, 1); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale update err=%v", err)
	}
	read, err := journal.GetExecution(ctx, created.ID)
	if err != nil || read.State != model.StateWaiting {
		t.Fatalf("read=%#v err=%v", read, err)
	}
}

func TestGetExecutionByMutationRecoversExactPreparedExecution(t *testing.T) {
	ctx := context.Background()
	journal, _, now := openTestJournal(t)
	mutation := contracts.MutationKey{Scope: "dispatch:create", Key: "stable", InputDigest: hash('r')}
	created, _, err := journal.CreateExecution(ctx, sampleExecution(now), mutation)
	if err != nil {
		t.Fatal(err)
	}
	recovered, found, err := journal.GetExecutionByMutation(ctx, mutation)
	if err != nil || !found || recovered.ID != created.ID {
		t.Fatalf("recovered=%#v found=%v err=%v", recovered, found, err)
	}
	_, _, err = journal.GetExecutionByMutation(ctx, contracts.MutationKey{Scope: mutation.Scope, Key: mutation.Key, InputDigest: hash('x')})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("changed digest did not conflict: %v", err)
	}
}

func TestRefusedAdmissionReleasesIdempotencyKey(t *testing.T) {
	ctx := context.Background()
	journal, _, now := openTestJournal(t)
	mutation := contracts.MutationKey{Scope: "execution:continue", Key: "turn-2", InputDigest: hash('a')}
	created, _, err := journal.CreateExecution(ctx, sampleExecution(now), mutation)
	if err != nil {
		t.Fatal(err)
	}
	terminal := now.Add(time.Second)
	created.State = model.StateCancelled
	created.Liveness = model.LivenessExited
	created.TerminalAt = &terminal
	created.UpdatedAt = terminal
	created.Observation.ObservedAt = terminal
	source := admissionRefusedSource
	created.SourceState = &source
	if _, err := journal.UpdateExecution(ctx, created, created.Revision); err != nil {
		t.Fatal(err)
	}
	if got, found, err := journal.GetExecutionByMutation(ctx, mutation); err != nil || found || !got.ID.IsZero() {
		t.Fatalf("refused reservation must not be returned by GetExecutionByMutation: got=%#v found=%v err=%v", got, found, err)
	}
	replaced, reused, err := journal.CreateExecution(ctx, sampleExecution(now.Add(2*time.Second)), mutation)
	if err != nil || reused || replaced.ID == created.ID {
		t.Fatalf("replace refused reservation: next=%#v reused=%v err=%v created=%s", replaced, reused, err, created.ID)
	}
	recovered, found, err := journal.GetExecutionByMutation(ctx, mutation)
	if err != nil || !found || recovered.ID != replaced.ID {
		t.Fatalf("replaced reservation recovered=%#v found=%v err=%v", recovered, found, err)
	}
	if err := journal.ClearMutation(ctx, mutation); err != nil {
		t.Fatal(err)
	}
	other := contracts.MutationKey{Scope: mutation.Scope, Key: mutation.Key, InputDigest: hash('b')}
	next, reused, err := journal.CreateExecution(ctx, sampleExecution(now.Add(3*time.Second)), other)
	if err != nil || reused || next.ID == replaced.ID {
		t.Fatalf("cleared key with new digest: next=%#v reused=%v err=%v", next, reused, err)
	}
}

func TestEventAppendIsAtomicContiguousAndDeduplicated(t *testing.T) {
	ctx := context.Background()
	journal, _, now := openTestJournal(t)
	execution, _, err := journal.CreateExecution(ctx, sampleExecution(now), contracts.MutationKey{})
	if err != nil {
		t.Fatal(err)
	}
	key, projection := semanticEvent(t, execution.Adapter, map[string]any{"event": "started"})
	event := model.Event{ExecutionID: execution.ID, Authority: execution.Authority, Adapter: execution.Adapter, Ordering: model.OrderingObservation, Kind: model.EventStarted, ObservedAt: now, DedupeKey: key, DedupeVersion: 1, Payload: map[string]any{"accepted": true}}
	first, reused, err := journal.AppendEvent(ctx, event, projection)
	if err != nil || reused || first.Sequence != 1 {
		t.Fatalf("first=%#v reused=%v err=%v", first, reused, err)
	}
	again, reused, err := journal.AppendEvent(ctx, event, projection)
	if err != nil || !reused || again.ID != first.ID || again.Sequence != 1 {
		t.Fatalf("again=%#v reused=%v err=%v", again, reused, err)
	}
	event.DedupeKey, projection = semanticEvent(t, execution.Adapter, map[string]any{"event": "progress"})
	event.Kind = model.EventProgress
	second, _, err := journal.AppendEvent(ctx, event, projection)
	if err != nil || second.Sequence != 2 {
		t.Fatalf("second=%#v err=%v", second, err)
	}
	events, err := journal.ListEvents(ctx, execution.ID, contracts.EventQuery{})
	if err != nil || len(events) != 2 || events[0].Sequence != 1 || events[1].Sequence != 2 {
		t.Fatalf("events=%#v err=%v", events, err)
	}
	event.DedupeKey = key
	_, different := semanticEvent(t, execution.Adapter, map[string]any{"event": "different"})
	if _, _, err := journal.AppendEvent(ctx, event, different); !errors.Is(err, ErrConflict) {
		t.Fatalf("producer dedupe mismatch err=%v", err)
	}
}

func TestObservedEventStateAndCallbackCommitAtomically(t *testing.T) {
	ctx := context.Background()
	journal, _, now := openTestJournal(t)
	execution, _, err := journal.CreateExecution(ctx, sampleExecution(now), contracts.MutationKey{})
	if err != nil {
		t.Fatal(err)
	}
	attention := model.StateAttention
	key, projection := semanticEvent(t, execution.Adapter, map[string]any{"attention": "permission"})
	event := model.Event{ExecutionID: execution.ID, Authority: execution.Authority, Adapter: execution.Adapter, Ordering: model.OrderingObservation, Kind: model.EventAttention, State: &attention, ObservedAt: now.Add(time.Second), DedupeKey: key, DedupeVersion: 1, Payload: map[string]any{"attention_kind": "permission"}}
	next := execution
	next.State = model.StateAttention
	next.Liveness = model.LivenessBlocked
	next.UpdatedAt = event.ObservedAt
	next.Observation.ObservedAt = event.ObservedAt
	stored, storedEvent, reused, err := journal.CommitObservedEvent(ctx, next, execution.Revision, event, projection)
	if err != nil || reused || stored.State != model.StateAttention || stored.Liveness != model.LivenessBlocked || stored.Revision != execution.Revision+1 || storedEvent.Kind != model.EventAttention {
		t.Fatalf("stored=%#v event=%#v reused=%v err=%v", stored, storedEvent, reused, err)
	}
	again, duplicate, reused, err := journal.CommitObservedEvent(ctx, stored, stored.Revision, event, projection)
	if err != nil || !reused || again.Revision != stored.Revision || duplicate.ID != storedEvent.ID {
		t.Fatalf("again=%#v event=%#v reused=%v err=%v", again, duplicate, reused, err)
	}
	invalid := stored
	invalid.State = model.StateCompleted
	if _, _, _, err := journal.CommitObservedEvent(ctx, invalid, stored.Revision, event, projection); !errors.Is(err, ErrConflict) {
		t.Fatalf("terminal observed state err=%v", err)
	}
}

func TestOnlyOneTerminalEventIsAccepted(t *testing.T) {
	ctx := context.Background()
	journal, _, now := openTestJournal(t)
	execution, _, _ := journal.CreateExecution(ctx, sampleExecution(now), contracts.MutationKey{})
	completed := model.StateCompleted
	key, projection := semanticEvent(t, execution.Adapter, map[string]any{"terminal": "completed"})
	event := model.Event{ExecutionID: execution.ID, Authority: execution.Authority, Adapter: execution.Adapter, Ordering: model.OrderingObservation, Kind: model.EventTerminal, State: &completed, ObservedAt: now, DedupeKey: key, DedupeVersion: 1, Payload: map[string]any{"result_available": true}}
	if _, _, err := journal.AppendEvent(ctx, event, projection); err != nil {
		t.Fatal(err)
	}
	failed := model.StateFailed
	event.State = &failed
	event.DedupeKey, projection = semanticEvent(t, execution.Adapter, map[string]any{"terminal": "failed"})
	if _, _, err := journal.AppendEvent(ctx, event, projection); !errors.Is(err, ErrTerminalConflict) {
		t.Fatalf("terminal conflict err=%v", err)
	}
}

func TestTerminalOutcomeStateEventAndContentCommitAtomically(t *testing.T) {
	ctx := context.Background()
	journal, _, now := openTestJournal(t)
	execution, _, err := journal.CreateExecution(ctx, sampleExecution(now), contracts.MutationKey{})
	if err != nil {
		t.Fatal(err)
	}
	terminalAt := now.Add(time.Second)
	next := execution
	next.State = model.StateCompleted
	next.Liveness = model.LivenessExited
	next.TerminalAt = &terminalAt
	next.UpdatedAt = terminalAt
	next.Observation.ObservedAt = terminalAt
	completed := model.StateCompleted
	key, projection := semanticEvent(t, execution.Adapter, map[string]any{"terminal": "outcome"})
	event := model.Event{ExecutionID: execution.ID, Authority: execution.Authority, Adapter: execution.Adapter, Ordering: model.OrderingObservation, Kind: model.EventTerminal, State: &completed, ObservedAt: terminalAt, DedupeKey: key, DedupeVersion: 1, Payload: map[string]any{"availability": "stored", "outcome_execution_id": execution.ID.String()}}
	outcome := model.Outcome{SchemaVersion: 1, ExecutionID: execution.ID, Revision: 1, State: completed, Availability: model.OutcomeStored, RecordedAt: terminalAt, Source: execution.Adapter, ResultRef: "agentctl://" + execution.OriginHostID.String() + "/" + execution.ID.String(), Content: &model.OutcomeContent{MediaType: "text/plain", Text: "answer", Preview: "answer", Bytes: 6, SHA256: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Truncated: false}}
	if _, _, _, _, err := journal.CommitTerminalOutcome(ctx, next, execution.Revision, outcome, event, projection); err == nil {
		t.Fatal("invalid outcome digest was accepted")
	}
	unchanged, err := journal.GetExecution(ctx, execution.ID)
	if err != nil || unchanged.State != model.StateRunning {
		t.Fatalf("failed commit changed execution: %#v err=%v", unchanged, err)
	}
	if events, err := journal.ListEvents(ctx, execution.ID, contracts.EventQuery{}); err != nil || len(events) != 0 {
		t.Fatalf("failed commit left events: %#v err=%v", events, err)
	}
	sum := sha256.Sum256([]byte("answer"))
	outcome.Content.SHA256 = "sha256:" + hex.EncodeToString(sum[:])
	storedExecution, storedOutcome, storedEvent, reused, err := journal.CommitTerminalOutcome(ctx, next, execution.Revision, outcome, event, projection)
	if err != nil || reused || storedExecution.State != model.StateCompleted || storedOutcome.Content == nil || storedEvent.Kind != model.EventTerminal {
		t.Fatalf("commit execution=%#v outcome=%#v event=%#v reused=%v err=%v", storedExecution, storedOutcome, storedEvent, reused, err)
	}
	readOutcome, err := journal.GetOutcome(ctx, execution.ID)
	if err != nil || readOutcome.Content == nil || readOutcome.Content.Text != "answer" {
		t.Fatalf("read outcome=%#v err=%v", readOutcome, err)
	}
	progressKey, progressProjection := semanticEvent(t, execution.Adapter, map[string]any{"progress": "late"})
	progress := model.Event{ExecutionID: execution.ID, Authority: execution.Authority, Adapter: execution.Adapter, Ordering: model.OrderingObservation, Kind: model.EventProgress, ObservedAt: terminalAt.Add(time.Second), DedupeKey: progressKey, DedupeVersion: 1}
	if _, _, err := journal.AppendEvent(ctx, progress, progressProjection); !errors.Is(err, ErrTerminalConflict) {
		t.Fatalf("late nonterminal event err=%v", err)
	}
}

func TestOwnerOnlyModesAndReadOnlyOpenDoNotCreate(t *testing.T) {
	root := testutil.TempDir(t)
	missing := filepath.Join(root, "missing", "journal.db")
	if _, err := Open(missing, Options{ReadOnly: true}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("read-only missing err=%v", err)
	}
	if _, err := os.Stat(filepath.Dir(missing)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only open created root: %v", err)
	}
	path := filepath.Join(root, "private", "journal.db")
	journal, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	_ = journal.Close()
	dirInfo, _ := os.Stat(filepath.Dir(path))
	fileInfo, _ := os.Stat(path)
	if dirInfo.Mode().Perm() != 0o700 || fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("modes dir=%04o file=%04o", dirInfo.Mode().Perm(), fileInfo.Mode().Perm())
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, Options{ReadOnly: true}); !errors.Is(err, ErrPermission) {
		t.Fatalf("unsafe file err=%v", err)
	}
}

func TestTerminalCannotReturnToRunning(t *testing.T) {
	ctx := context.Background()
	journal, _, now := openTestJournal(t)
	execution, _, _ := journal.CreateExecution(ctx, sampleExecution(now), contracts.MutationKey{})
	terminal := now.Add(time.Second)
	execution.State = model.StateCompleted
	execution.Liveness = model.LivenessExited
	execution.TerminalAt = &terminal
	execution.UpdatedAt = terminal
	execution.Observation.ObservedAt = terminal
	execution, err := journal.UpdateExecution(ctx, execution, 1)
	if err != nil {
		t.Fatal(err)
	}
	execution.State = model.StateRunning
	execution.TerminalAt = nil
	if _, err := journal.UpdateExecution(ctx, execution, 2); !errors.Is(err, ErrConflict) {
		t.Fatalf("terminal regression err=%v", err)
	}
}

func TestLatestEventOfKindReadsNewestFirst(t *testing.T) {
	ctx := context.Background()
	journal, _, now := openTestJournal(t)
	execution, _, err := journal.CreateExecution(ctx, sampleExecution(now), contracts.MutationKey{})
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := journal.LatestEventOfKind(ctx, execution.ID, model.EventAttention); err != nil || found {
		t.Fatalf("empty history found=%v err=%v", found, err)
	}
	var want model.Event
	for i, kind := range []model.EventKind{model.EventAttention, model.EventProgress, model.EventAttention, model.EventProgress} {
		key, projection := semanticEvent(t, execution.Adapter, map[string]any{"n": i})
		event := model.Event{ExecutionID: execution.ID, Authority: execution.Authority, Adapter: execution.Adapter, Ordering: model.OrderingObservation, Kind: kind, ObservedAt: now.Add(time.Duration(i) * time.Minute), DedupeKey: key, DedupeVersion: 1, Payload: map[string]any{}}
		stored, _, err := journal.AppendEvent(ctx, event, projection)
		if err != nil {
			t.Fatal(err)
		}
		if kind == model.EventAttention {
			want = stored
		}
	}
	got, found, err := journal.LatestEventOfKind(ctx, execution.ID, model.EventAttention)
	if err != nil || !found || got.ID != want.ID || got.Sequence != 3 {
		t.Fatalf("latest attention=%+v found=%v err=%v want sequence 3 %s", got, found, err, want.ID)
	}
}

func TestListEventsAfterMaxUint64ReturnsEmpty(t *testing.T) {
	ctx := context.Background()
	journal, _, now := openTestJournal(t)
	created, _, err := journal.CreateExecution(ctx, sampleExecution(now), contracts.MutationKey{})
	if err != nil {
		t.Fatal(err)
	}
	key, proj := semanticEvent(t, created.Adapter, map[string]any{"event": "started"})
	ev := model.Event{ExecutionID: created.ID, Authority: created.Authority, Adapter: created.Adapter, Ordering: model.OrderingObservation, Kind: model.EventStarted, ObservedAt: now, DedupeKey: key, DedupeVersion: 1, Payload: map[string]any{"accepted": true}}
	if _, _, err := journal.AppendEvent(ctx, ev, proj); err != nil {
		t.Fatal(err)
	}
	events, err := journal.ListEvents(ctx, created.ID, contracts.EventQuery{AfterSequence: math.MaxUint64})
	if err != nil || len(events) != 0 {
		t.Fatalf("AfterSequence=MaxUint64 wrapped around: events=%#v err=%v", events, err)
	}
}

func TestTerminalExecutionAcceptsTerminalConflictHealthEventOnly(t *testing.T) {
	ctx := context.Background()
	journal, _, now := openTestJournal(t)
	created, _, err := journal.CreateExecution(ctx, sampleExecution(now), contracts.MutationKey{})
	if err != nil {
		t.Fatal(err)
	}
	term := now.Add(time.Second)
	created.State = model.StateCompleted
	created.Liveness = model.LivenessExited
	created.TerminalAt = &term
	created.UpdatedAt = term
	created.Observation.ObservedAt = term
	if _, err := journal.UpdateExecution(ctx, created, created.Revision); err != nil {
		t.Fatal(err)
	}
	conflictSrc := "terminal_conflict"
	k1, p1 := semanticEvent(t, created.Adapter, map[string]any{"event": "terminal_conflict"})
	evConflict := model.Event{ExecutionID: created.ID, Authority: created.Authority, Adapter: created.Adapter, Ordering: model.OrderingObservation, Kind: model.EventHealth, SourceState: &conflictSrc, ObservedAt: term, DedupeKey: k1, DedupeVersion: 1, Payload: map[string]any{"reason": "terminal_conflict"}}
	if _, _, err := journal.AppendEvent(ctx, evConflict, p1); err != nil {
		t.Fatalf("terminal execution rejected terminal_conflict health event: %v", err)
	}
	otherSrc := "probe_failed"
	k2, p2 := semanticEvent(t, created.Adapter, map[string]any{"event": "probe_failed"})
	evOther := model.Event{ExecutionID: created.ID, Authority: created.Authority, Adapter: created.Adapter, Ordering: model.OrderingObservation, Kind: model.EventHealth, SourceState: &otherSrc, ObservedAt: term, DedupeKey: k2, DedupeVersion: 1, Payload: map[string]any{"reason": "probe_failed"}}
	if _, _, err := journal.AppendEvent(ctx, evOther, p2); !errors.Is(err, ErrTerminalConflict) {
		t.Fatalf("non-conflict health event error = %v, want ErrTerminalConflict", err)
	}
}
