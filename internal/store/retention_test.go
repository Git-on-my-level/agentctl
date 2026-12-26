package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.etcd.io/bbolt"

	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/diagnostic"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/testutil"
)

func seedTerminalForRetention(t *testing.T, journal *Journal, createdAt time.Time, mutation contracts.MutationKey, progressCounts ...int) model.Execution {
	t.Helper()
	ctx := context.Background()
	initial := sampleExecution(createdAt)
	initial.CreatedAt = createdAt
	initial.UpdatedAt = createdAt
	initial.Observation.ObservedAt = createdAt
	initial.Capabilities.NegotiatedAt = createdAt
	execution, _, err := journal.CreateExecution(ctx, initial, mutation)
	if err != nil {
		t.Fatal(err)
	}
	progressCount := 0
	if len(progressCounts) > 0 {
		progressCount = progressCounts[0]
	}
	for i := 0; i < progressCount; i++ {
		projection := map[string]any{"retention_progress": i}
		key, canonical := semanticEvent(t, execution.Adapter, projection)
		event := model.Event{ExecutionID: execution.ID, Authority: execution.Authority, Adapter: execution.Adapter, Ordering: model.OrderingObservation, Kind: model.EventProgress, ObservedAt: createdAt, DedupeKey: key, DedupeVersion: 1, Payload: projection}
		if _, _, err := journal.AppendEvent(ctx, event, canonical); err != nil {
			t.Fatal(err)
		}
	}
	terminalAt := createdAt.Add(time.Minute)
	next := execution
	next.State = model.StateCompleted
	next.Liveness = model.LivenessExited
	next.TerminalAt = &terminalAt
	next.UpdatedAt = terminalAt
	next.Observation.ObservedAt = terminalAt
	text := "retained result for " + execution.ID.String()
	sum := sha256.Sum256([]byte(text))
	outcome := model.Outcome{
		SchemaVersion: model.SchemaVersion, ExecutionID: execution.ID, Revision: 1,
		State: model.StateCompleted, Availability: model.OutcomeStored, RecordedAt: terminalAt,
		Source: execution.Adapter, ResultRef: "agentctl://" + execution.OriginHostID.String() + "/" + execution.ID.String(),
		Content: &model.OutcomeContent{MediaType: "text/plain", Text: text, Preview: text, Bytes: len(text), SHA256: "sha256:" + hex.EncodeToString(sum[:])},
	}
	key, projection := semanticEvent(t, execution.Adapter, map[string]any{"retention": execution.ID.String()})
	state := model.StateCompleted
	event := model.Event{ExecutionID: execution.ID, Authority: execution.Authority, Adapter: execution.Adapter, Ordering: model.OrderingObservation, Kind: model.EventTerminal, State: &state, ObservedAt: terminalAt, DedupeKey: key, DedupeVersion: 1, Payload: map[string]any{"result_available": true}}
	stored, _, _, _, err := journal.CommitTerminalOutcome(ctx, next, execution.Revision, outcome, event, projection)
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

func TestInventoryIsAggregateAndReadOnly(t *testing.T) {
	ctx := context.Background()
	journal, _, now := openTestJournal(t)
	seedTerminalForRetention(t, journal, now.Add(-48*time.Hour), contracts.MutationKey{})
	infoBefore, err := InventoryFileState(journal.path)
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := journal.Inventory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	infoAfter, err := InventoryFileState(journal.path)
	if err != nil {
		t.Fatal(err)
	}
	if infoBefore != infoAfter {
		t.Fatalf("inventory changed journal file: before=%#v after=%#v", infoBefore, infoAfter)
	}
	if inventory.Executions.Total != 1 || inventory.Executions.Terminal != 1 || inventory.Executions.Events != 1 || inventory.Executions.Outcomes != 1 || inventory.Executions.ResultBytes == 0 {
		t.Fatalf("unexpected inventory: %#v", inventory)
	}
	if inventory.FileBytes == 0 || inventory.LogicalBytes == 0 || len(inventory.Buckets) == 0 {
		t.Fatalf("missing usage: %#v", inventory)
	}
}

type inventoryFileState struct {
	Size    int64
	ModTime int64
}

func InventoryFileState(path string) (inventoryFileState, error) {
	info, err := os.Stat(path)
	if err != nil {
		return inventoryFileState{}, err
	}
	return inventoryFileState{Size: info.Size(), ModTime: info.ModTime().UnixNano()}, nil
}

func TestCleanupPlanApplyIsExactAtomicAndIdempotent(t *testing.T) {
	ctx := context.Background()
	journal, _, now := openTestJournal(t)
	mutation := contracts.MutationKey{Scope: "execution:run", Key: "retention-old", InputDigest: hash('b')}
	old := seedTerminalForRetention(t, journal, now.Add(-72*time.Hour), mutation)
	recent := seedTerminalForRetention(t, journal, now.Add(-2*time.Hour), contracts.MutationKey{})
	running, _, err := journal.CreateExecution(ctx, sampleExecution(now), contracts.MutationKey{})
	if err != nil {
		t.Fatal(err)
	}
	cutoff := now.Add(-24 * time.Hour)
	plan, err := journal.PlanCleanup(ctx, cutoff, CleanupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Eligible) != 1 || plan.Eligible[0].ExecutionID != old.ID.String() || plan.Records.Executions != 1 || plan.Records.Events != 1 || plan.Records.Outcomes != 1 || plan.Records.ReplayTombstones != 1 || plan.LogicalBytes == 0 {
		t.Fatalf("unexpected plan: %#v", plan)
	}
	if _, err := journal.GetExecution(ctx, old.ID); err != nil {
		t.Fatalf("planning wrote journal: %v", err)
	}
	applied, err := journal.ApplyCleanup(ctx, cutoff, plan.PlanDigest, CleanupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !applied.Applied || applied.PlanDigest != plan.PlanDigest || applied.Records.Total() != plan.Records.Total() {
		t.Fatalf("applied plan differs: plan=%#v applied=%#v", plan, applied)
	}
	if _, err := journal.GetExecution(ctx, old.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old execution remains: %v", err)
	}
	if _, err := journal.GetOutcome(ctx, old.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old outcome remains: %v", err)
	}
	if _, err := journal.GetExecution(ctx, recent.ID); err != nil {
		t.Fatalf("recent execution removed: %v", err)
	}
	if _, err := journal.GetExecution(ctx, running.ID); err != nil {
		t.Fatalf("running execution removed: %v", err)
	}
	afterPlan, err := journal.PlanCleanup(ctx, cutoff, CleanupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	again, err := journal.ApplyCleanup(ctx, cutoff, afterPlan.PlanDigest, CleanupOptions{})
	if err != nil || !again.Applied || len(again.Eligible) != 0 || again.Records.Total() != 0 {
		t.Fatalf("repeat apply is not an idempotent no-op: %#v err=%v", again, err)
	}
	// Cleanup keeps only a compact refusal record for the request key.
	if _, _, err := journal.CreateExecution(ctx, sampleExecution(now), mutation); !errors.Is(err, ErrReplayExpired) {
		t.Fatalf("cleaned request key relaunched work: %v", err)
	}

}

func TestCleanupApplyRejectsStaleReviewedPlan(t *testing.T) {
	ctx := context.Background()
	journal, _, now := openTestJournal(t)
	seedTerminalForRetention(t, journal, now.Add(-72*time.Hour), contracts.MutationKey{})
	cutoff := now.Add(-24 * time.Hour)
	plan, err := journal.PlanCleanup(ctx, cutoff, CleanupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	additional := seedTerminalForRetention(t, journal, now.Add(-48*time.Hour), contracts.MutationKey{})
	if _, err := journal.ApplyCleanup(ctx, cutoff, plan.PlanDigest, CleanupOptions{}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale reviewed plan was accepted: %v", err)
	}
	if _, err := journal.GetExecution(ctx, additional.ID); err != nil {
		t.Fatalf("failed digest check partially deleted data: %v", err)
	}
}

func TestCleanupProtectsActiveSubscriptionAndOutboxReceipt(t *testing.T) {
	ctx := context.Background()
	journal, _, now := openTestJournal(t)

	activeProtected := seedTerminalForRetention(t, journal, now.Add(-96*time.Hour), contracts.MutationKey{})
	active := durableTestSubscription(durableTestID(ids.TypeSubscription, 990))
	active.Filter.ExecutionIDs = []string{activeProtected.ID.String()}
	// Attention only: an all-kinds subscription to this already-terminal
	// execution would backfill its terminal delivery.
	active.Filter.Kinds = []string{string(model.EventAttention)}
	if _, _, err := journal.PutSubscription(ctx, active); err != nil {
		t.Fatal(err)
	}

	// Seed an active terminal subscription before completion so fan-out leaves a
	// durable delivery. Acknowledging it stops the subscription, but both the
	// outbox record and receipt continue to protect the execution.
	createdAt := now.Add(-72 * time.Hour)
	initial := sampleExecution(createdAt)
	initial.CreatedAt, initial.UpdatedAt, initial.Observation.ObservedAt, initial.Capabilities.NegotiatedAt = createdAt, createdAt, createdAt, createdAt
	outboxExecution, _, err := journal.CreateExecution(ctx, initial, contracts.MutationKey{})
	if err != nil {
		t.Fatal(err)
	}
	callbackSub := durableTestSubscription(durableTestID(ids.TypeSubscription, 991))
	callbackSub.Filter.ExecutionIDs = []string{outboxExecution.ID.String()}
	callbackSub.Filter.Kinds = []string{string(model.EventTerminal)}
	callbackSub.AutoExpireOnTerminal = true
	if _, _, err := journal.PutSubscription(ctx, callbackSub); err != nil {
		t.Fatal(err)
	}
	terminalAt := createdAt.Add(time.Minute)
	next := outboxExecution
	next.State, next.Liveness, next.TerminalAt, next.UpdatedAt, next.Observation.ObservedAt = model.StateCompleted, model.LivenessExited, &terminalAt, terminalAt, terminalAt
	text := "callback result"
	sum := sha256.Sum256([]byte(text))
	outcome := model.Outcome{SchemaVersion: 1, ExecutionID: outboxExecution.ID, Revision: 1, State: model.StateCompleted, Availability: model.OutcomeStored, RecordedAt: terminalAt, Source: outboxExecution.Adapter, ResultRef: "agentctl://" + outboxExecution.OriginHostID.String() + "/" + outboxExecution.ID.String(), Content: &model.OutcomeContent{MediaType: "text/plain", Text: text, Preview: text, Bytes: len(text), SHA256: "sha256:" + hex.EncodeToString(sum[:])}}
	key, projection := semanticEvent(t, outboxExecution.Adapter, map[string]any{"terminal": "callback"})
	state := model.StateCompleted
	event := model.Event{ExecutionID: outboxExecution.ID, Authority: outboxExecution.Authority, Adapter: outboxExecution.Adapter, Ordering: model.OrderingObservation, Kind: model.EventTerminal, State: &state, ObservedAt: terminalAt, DedupeKey: key, DedupeVersion: 1, Payload: map[string]any{"result_available": true}}
	if _, _, _, _, err := journal.CommitTerminalOutcome(ctx, next, outboxExecution.Revision, outcome, event, projection); err != nil {
		t.Fatal(err)
	}
	pending, err := journal.ListPendingDeliveries(ctx)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending=%#v err=%v", pending, err)
	}
	if err := journal.Ack(ctx, pending[0].ID); err != nil {
		t.Fatal(err)
	}

	plan, err := journal.PlanCleanup(ctx, now.Add(-24*time.Hour), CleanupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Eligible) != 0 || len(plan.Protected) != 2 {
		t.Fatalf("protected records were eligible: %#v", plan)
	}
	reasons := map[string][]string{}
	for _, item := range plan.Protected {
		reasons[item.ExecutionID] = item.Reasons
	}
	if !containsReason(reasons[activeProtected.ID.String()], "active_subscription") {
		t.Fatalf("active subscription reason missing: %#v", reasons)
	}
	if !containsReason(reasons[outboxExecution.ID.String()], "outbox_delivery") || !containsReason(reasons[outboxExecution.ID.String()], "delivery_receipt") {
		t.Fatalf("delivery protection reasons missing: %#v", reasons)
	}
	if _, err := journal.ApplyCleanup(ctx, now.Add(-24*time.Hour), plan.PlanDigest, CleanupOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.GetExecution(ctx, activeProtected.ID); err != nil {
		t.Fatalf("active reference deleted: %v", err)
	}
	if _, err := journal.GetExecution(ctx, outboxExecution.ID); err != nil {
		t.Fatalf("delivery reference deleted: %v", err)
	}
}

func TestCleanupProtectsPromotionGraph(t *testing.T) {
	ctx := context.Background()
	journal, _, now := openTestJournal(t)
	oneID, _ := ids.FromPayload(ids.TypeExecution, 1200)
	twoID, _ := ids.FromPayload(ids.TypeExecution, 1201)
	promotionKey := hash('c')
	create := func(id ids.ID, other ids.ID, role string) model.Execution {
		createdAt := now.Add(-72 * time.Hour)
		value := sampleExecution(createdAt)
		value.ID = ids.ExecutionID(id.String())
		value.CreatedAt, value.UpdatedAt, value.Observation.ObservedAt, value.Capabilities.NegotiatedAt = createdAt, createdAt, createdAt, createdAt
		value.Promotion = &model.PromotionLink{Role: role, CounterpartExecutionID: ids.ExecutionID(other.String()), PromotionKey: promotionKey, State: model.PromotionActive}
		created, _, err := journal.CreateExecution(ctx, value, contracts.MutationKey{})
		if err != nil {
			t.Fatal(err)
		}
		terminalAt := createdAt.Add(time.Minute)
		created.State, created.Liveness, created.TerminalAt, created.UpdatedAt, created.Observation.ObservedAt = model.StateCompleted, model.LivenessExited, &terminalAt, terminalAt, terminalAt
		created, err = journal.UpdateExecution(ctx, created, created.Revision)
		if err != nil {
			t.Fatal(err)
		}
		return created
	}
	one := create(oneID, twoID, "source")
	two := create(twoID, oneID, "target")
	plan, err := journal.PlanCleanup(ctx, now.Add(-24*time.Hour), CleanupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Eligible) != 0 || len(plan.Protected) != 2 || !containsReason(plan.Protected[0].Reasons, "promotion_reference") || !containsReason(plan.Protected[1].Reasons, "promotion_reference") {
		t.Fatalf("promotion graph was not protected: %#v", plan)
	}
	if _, err := journal.ApplyCleanup(ctx, now.Add(-24*time.Hour), plan.PlanDigest, CleanupOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.GetExecution(ctx, one.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.GetExecution(ctx, two.ID); err != nil {
		t.Fatal(err)
	}
}

func TestCleanupPropagatesReferenceProtectionAcrossEligibleGraph(t *testing.T) {
	ctx := context.Background()
	journal, _, now := openTestJournal(t)
	parent := seedTerminalForRetention(t, journal, now.Add(-72*time.Hour), contracts.MutationKey{})
	createdAt := now.Add(-71 * time.Hour)
	childValue := sampleExecution(createdAt)
	childValue.CreatedAt, childValue.UpdatedAt, childValue.Observation.ObservedAt, childValue.Capabilities.NegotiatedAt = createdAt, createdAt, createdAt, createdAt
	childValue.ParentExecutionID = &parent.ID
	child, _, err := journal.CreateExecution(ctx, childValue, contracts.MutationKey{})
	if err != nil {
		t.Fatal(err)
	}
	terminalAt := createdAt.Add(time.Minute)
	child.State, child.Liveness, child.TerminalAt, child.UpdatedAt, child.Observation.ObservedAt = model.StateCompleted, model.LivenessExited, &terminalAt, terminalAt, terminalAt
	if _, err := journal.UpdateExecution(ctx, child, child.Revision); err != nil {
		t.Fatal(err)
	}
	active := durableTestSubscription(durableTestID(ids.TypeSubscription, 1300))
	active.Filter.ExecutionIDs = []string{parent.ID.String()}
	if _, _, err := journal.PutSubscription(ctx, active); err != nil {
		t.Fatal(err)
	}
	plan, err := journal.PlanCleanup(ctx, now.Add(-24*time.Hour), CleanupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Eligible) != 0 || len(plan.Protected) != 2 {
		t.Fatalf("linked eligible sibling was not protected: %#v", plan)
	}
	reasons := map[string][]string{}
	for _, item := range plan.Protected {
		reasons[item.ExecutionID] = item.Reasons
	}
	if !containsReason(reasons[child.ID.String()], "execution_graph_reference") {
		t.Fatalf("graph protection was not propagated: %#v", reasons)
	}
}

func containsReason(reasons []string, want string) bool {
	for _, reason := range reasons {
		if reason == want {
			return true
		}
	}
	return false
}

// openRetentionJournalWithEpoch opens a journal whose acknowledgement epoch is
// set to an explicit instant so a test can seed terminals on both sides of it.
func openRetentionJournalWithEpoch(t *testing.T, epoch time.Time) *Journal {
	t.Helper()
	generator := &sequenceGenerator{next: map[ids.Type]uint64{ids.TypeHost: 100, ids.TypeExecution: 200, ids.TypeEvent: 300}}
	path := filepath.Join(testutil.TempDir(t), "state", "journal.db")
	journal, err := Open(path, Options{Generator: generator, Clock: func() time.Time { return epoch }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = journal.Close() })
	return journal
}

func planReasons(plan CleanupPlan, id ids.ExecutionID) []string {
	for _, protected := range plan.Protected {
		if protected.ExecutionID == id.String() {
			return protected.Reasons
		}
	}
	return nil
}

func planIsEligible(plan CleanupPlan, id ids.ExecutionID) bool {
	for _, eligible := range plan.Eligible {
		if eligible.ExecutionID == id.String() {
			return true
		}
	}
	return false
}

func TestCleanupProtectsUnreconciledTerminalResults(t *testing.T) {
	ctx := context.Background()
	epoch := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	journal := openRetentionJournalWithEpoch(t, epoch)
	preEpoch := seedTerminalForRetention(t, journal, epoch.Add(-48*time.Hour), contracts.MutationKey{})
	uncollected := seedTerminalForRetention(t, journal, epoch.Add(time.Hour), contracts.MutationKey{})
	collected := seedTerminalForRetention(t, journal, epoch.Add(2*time.Hour), contracts.MutationKey{})
	if _, _, err := journal.AcknowledgeExecution(ctx, collected.ID, AcknowledgementResult); err != nil {
		t.Fatal(err)
	}
	cutoff := epoch.Add(72 * time.Hour)

	plan, err := journal.PlanCleanup(ctx, cutoff, CleanupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if reasons := planReasons(plan, uncollected.ID); len(reasons) != 1 || reasons[0] != "result_unreconciled" {
		t.Fatalf("uncollected terminal is not protected as unreconciled: %#v", plan.Protected)
	}
	if plan.PreTrackingUnreconciled != 1 {
		t.Fatalf("pre_tracking_unreconciled=%d", plan.PreTrackingUnreconciled)
	}
	if plan.ProtectedUnreconciled != 1 {
		t.Fatalf("protected_unreconciled=%d want 1: %#v", plan.ProtectedUnreconciled, plan)
	}
	if plan.IncludeUnreconciled {
		t.Fatalf("default plan opted into unreconciled deletion: %#v", plan)
	}
	// A journal older than acknowledgement tracking must stay cleanable, and a
	// collected result must not be retained forever by this rule.
	if !planIsEligible(plan, preEpoch.ID) {
		t.Fatalf("pre-epoch terminal became uncleanable: %#v", plan)
	}
	if !planIsEligible(plan, collected.ID) {
		t.Fatalf("acknowledged terminal was protected: %#v", plan)
	}

	// Applying the protective plan must leave the uncollected result intact.
	if _, err := journal.ApplyCleanup(ctx, cutoff, plan.PlanDigest, CleanupOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.GetOutcome(ctx, uncollected.ID); err != nil {
		t.Fatalf("uncollected result was deleted: %v", err)
	}
	if _, err := journal.GetExecution(ctx, preEpoch.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("pre-epoch terminal survived: %v", err)
	}
	if _, err := journal.GetExecution(ctx, collected.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("acknowledged terminal survived: %v", err)
	}
}

func TestCleanupIncludeUnreconciledIsAnExplicitOptOutWithADistinctDigest(t *testing.T) {
	ctx := context.Background()
	epoch := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	journal := openRetentionJournalWithEpoch(t, epoch)
	uncollected := seedTerminalForRetention(t, journal, epoch.Add(time.Hour), contracts.MutationKey{})
	cutoff := epoch.Add(72 * time.Hour)

	protective, err := journal.PlanCleanup(ctx, cutoff, CleanupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	permissive, err := journal.PlanCleanup(ctx, cutoff, CleanupOptions{IncludeUnreconciled: true})
	if err != nil {
		t.Fatal(err)
	}
	if !permissive.IncludeUnreconciled || permissive.ProtectedUnreconciled != 0 {
		t.Fatalf("opt-out plan still protects uncollected results: %#v", permissive)
	}
	if !planIsEligible(permissive, uncollected.ID) {
		t.Fatalf("opt-out plan did not select the uncollected terminal: %#v", permissive)
	}
	if protective.PlanDigest == permissive.PlanDigest {
		t.Fatalf("opting into unreconciled deletion did not change the plan digest: %s", protective.PlanDigest)
	}

	// A digest reviewed under one policy must not authorize the other.
	if _, err := journal.ApplyCleanup(ctx, cutoff, permissive.PlanDigest, CleanupOptions{}); !errors.Is(err, ErrConflict) {
		t.Fatalf("permissive digest applied under the protective policy: %v", err)
	}
	if _, err := journal.ApplyCleanup(ctx, cutoff, protective.PlanDigest, CleanupOptions{IncludeUnreconciled: true}); !errors.Is(err, ErrConflict) {
		t.Fatalf("protective digest applied under the permissive policy: %v", err)
	}
	if _, err := journal.ApplyCleanup(ctx, cutoff, permissive.PlanDigest, CleanupOptions{IncludeUnreconciled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.GetExecution(ctx, uncollected.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("explicit opt-out did not delete the uncollected terminal: %v", err)
	}
}

func TestCleanupPlansAndRemovesDiagnosticSibling(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	execution := seedTerminalForRetention(t, j, now.Add(-48*time.Hour), contracts.MutationKey{})
	dir := filepath.Dir(j.path)
	o, err := diagnostic.OpenOutputs(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	path, err := o.Write(execution.ID.String(), []byte("private native output"))
	o.Close()
	if err != nil {
		t.Fatal(err)
	}
	// Attach a pointer without changing any result bytes or journal history.
	err = j.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bOutcomes)
		var outcome model.Outcome
		if err := json.Unmarshal(b.Get([]byte(execution.ID.String())), &outcome); err != nil {
			return err
		}
		outcome.OutputRef = path
		raw, err := json.Marshal(outcome)
		if err != nil {
			return err
		}
		return b.Put([]byte(execution.ID.String()), raw)
	})
	if err != nil {
		t.Fatal(err)
	}
	cutoff := now.Add(-24 * time.Hour)
	plan, err := j.PlanCleanup(ctx, cutoff, CleanupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.DiagnosticFiles != 1 || plan.DiagnosticBytes != int64(len("private native output")) || len(plan.Eligible) != 1 || plan.Eligible[0].DiagnosticFile == nil {
		t.Fatalf("plan=%#v", plan)
	}
	os.WriteFile(path, []byte("replacement output"), 0600)
	if _, err := j.ApplyCleanup(ctx, cutoff, plan.PlanDigest, CleanupOptions{}); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed file accepted: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("stale plan deleted file", err)
	}
	plan, err = j.PlanCleanup(ctx, cutoff, CleanupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	applied, err := j.ApplyCleanup(ctx, cutoff, plan.PlanDigest, CleanupOptions{})
	if err != nil || !applied.Applied || applied.DiagnosticFiles != 1 {
		t.Fatal(applied, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("diagnostic retained", err)
	}
	inventory, err := j.Inventory(ctx)
	if err != nil || inventory.Executions.Total != 0 {
		t.Fatal(inventory, err)
	}
}
func TestCleanupIncludesLegacyDiagnosticPointer(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	execution := seedTerminalForRetention(t, j, now.Add(-48*time.Hour), contracts.MutationKey{})
	path := filepath.Join(filepath.Dir(j.path), "failed-output-12345.txt")
	if err := os.WriteFile(path, []byte("legacy output"), 0600); err != nil {
		t.Fatal(err)
	}
	err := j.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bOutcomes)
		var outcome model.Outcome
		json.Unmarshal(b.Get([]byte(execution.ID.String())), &outcome)
		outcome.OutputRef = path
		raw, _ := json.Marshal(outcome)
		return b.Put([]byte(execution.ID.String()), raw)
	})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := j.PlanCleanup(ctx, now, CleanupOptions{})
	if err != nil || plan.DiagnosticFiles != 1 {
		t.Fatal(plan, err)
	}
	if _, err := j.ApplyCleanup(ctx, now, plan.PlanDigest, CleanupOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("legacy sibling retained", err)
	}
}

func TestCleanupHandlesEvictedDiagnosticWithoutDroppingRecordOnBusyCache(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	execution := seedTerminalForRetention(t, j, now.Add(-48*time.Hour), contracts.MutationKey{})
	outputs, err := diagnostic.OpenOutputs(filepath.Dir(j.path), true)
	if err != nil {
		t.Fatal(err)
	}
	path, err := outputs.Write(execution.ID.String(), []byte("private diagnostic"))
	outputs.Close()
	if err != nil {
		t.Fatal(err)
	}
	// Eviction may remove a diagnostic while its owning execution remains.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	plan, err := j.PlanCleanup(ctx, now, CleanupOptions{})
	if err != nil || plan.DiagnosticFiles != 0 || len(plan.Eligible) != 1 {
		t.Fatal(plan, err)
	}
	outputs, err = diagnostic.OpenOutputs(filepath.Dir(j.path), true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := j.ApplyCleanup(ctx, now, plan.PlanDigest, CleanupOptions{}); err == nil {
		t.Fatal("cleanup ignored busy cache")
	}
	outputs.Close()
	if _, err := j.GetExecution(ctx, execution.ID); err != nil {
		t.Fatal("busy cleanup dropped record", err)
	}
	if _, err := j.ApplyCleanup(ctx, now, plan.PlanDigest, CleanupOptions{}); err != nil {
		t.Fatal("missing diagnostic blocked cleanup", err)
	}
}

func TestPlanCleanupProtectsRemoteForwardedRowUsingCreatedAtEpoch(t *testing.T) {
	ctx := context.Background()
	j, _, _ := openTestJournal(t)
	idx, err := j.AcknowledgementIndex(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Remote clock skew: TerminalAt precedes local acknowledgement epoch,
	// while local CreatedAt is at/after epoch.
	remoteTerm := idx.Epoch.Add(-2 * time.Hour)
	localCreated := idx.Epoch.Add(time.Minute)
	remoteID := ids.ExecutionID(durableTestID(ids.TypeExecution, 980))
	remoteHostID := ids.HostID(durableTestID(ids.TypeHost, 981))
	exec := sampleExecution(localCreated)
	exec.CreatedAt = localCreated
	exec.UpdatedAt = localCreated
	exec.State = model.StateCompleted
	exec.Liveness = model.LivenessExited
	exec.TerminalAt = &remoteTerm
	exec.Delegation = &model.DelegationBinding{
		RequestSHA256:       hash('d'),
		ConfigurationSHA256: hash('e'),
		Requested:           []byte(`{"harness":"codex","model":"gpt-5"}`),
		Resolved: model.DelegationTarget{
			Harness:   "codex",
			Model:     "gpt-5",
			Host:      "worker-1",
			Authority: model.AuthorityNative,
		},
		RemotePlan: &model.DelegationRemotePlan{
			Host:           "worker-1",
			SSHDestination: "worker-1.example",
			ExecutionID:    remoteID,
			OriginHostID:   remoteHostID,
		},
	}
	created, _, err := j.CreateExecution(ctx, exec, contracts.MutationKey{})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := j.PlanCleanup(ctx, localCreated.Add(time.Hour), CleanupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.PreTrackingUnreconciled != 0 || plan.ProtectedUnreconciled != 1 || len(plan.Eligible) != 0 {
		t.Fatalf("remote-forwarded unreconciled row not protected by local CreatedAt epoch: %+v (id=%s)", plan, created.ID)
	}
}
