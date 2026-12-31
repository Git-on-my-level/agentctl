package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"go.etcd.io/bbolt"
)

func storedDelegationFixture() *model.DelegationBinding {
	return &model.DelegationBinding{RequestSHA256: hash('a'), ConfigurationSHA256: hash('b'), Requested: json.RawMessage(`{"family":"grok"}`), Resolved: model.DelegationTarget{Harness: "cursor", Family: "grok", Model: "cursor-grok-4.6-high", Host: "local", Authority: model.AuthorityNative}, Defaulted: []string{"model", "host"}}
}

func TestDelegationSurvivesLegacyProjectionRewrite(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	initial := sampleExecution(now)
	initial.Delegation = storedDelegationFixture()
	initial.Delegation.NativePlan = &model.DelegationNativePlan{Env: []string{"REVIEWED_MODEL=example"}, Argv: []string{"cursor-agent", "--print"}, PromptDelivery: "argv"}
	mutation := contracts.MutationKey{Scope: "execution:delegate", Key: "request-01", InputDigest: hash('a')}
	created, _, err := j.CreateExecution(ctx, initial, mutation)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an already-running older supervisor: unknown JSON fields vanish
	// when its older Execution struct is marshaled back to the same record.
	err = j.db.Update(func(tx *bbolt.Tx) error {
		legacy := created
		legacy.Delegation = nil
		body, e := json.Marshal(legacy)
		if e != nil {
			return e
		}
		return tx.Bucket(bExecutions).Put([]byte(created.ID.String()), body)
	})
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := j.GetExecution(ctx, created.ID)
	if err != nil || !reflect.DeepEqual(recovered.Delegation, created.Delegation) {
		t.Fatalf("recovered=%#v error=%v", recovered.Delegation, err)
	}
	replay, found, err := j.GetExecutionByMutation(ctx, mutation)
	if err != nil || !found || replay.Delegation == nil {
		t.Fatalf("replay=%#v found=%v err=%v", replay, found, err)
	}
	reused, wasReused, err := j.CreateExecution(ctx, initial, mutation)
	if err != nil || !wasReused || reused.Delegation == nil {
		t.Fatalf("reuse=%#v reused=%v err=%v", reused, wasReused, err)
	}
	// A new writer must still be able to finalize after the old writer dropped
	// metadata; the prior state used in transition validation is hydrated too.
	recovered.UpdatedAt = now.Add(time.Second)
	recovered.Observation.ObservedAt = recovered.UpdatedAt
	if _, err := j.UpdateExecution(ctx, recovered, recovered.Revision); err != nil {
		t.Fatal(err)
	}
	// A contradictory copy is corruption, never a mutable-default selection.
	err = j.db.Update(func(tx *bbolt.Tx) error {
		bad := created
		copy := *bad.Delegation
		copy.Resolved.Model = "other"
		bad.Delegation = &copy
		body, e := json.Marshal(bad)
		if e != nil {
			return e
		}
		return tx.Bucket(bExecutions).Put([]byte(created.ID.String()), body)
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := j.GetExecution(ctx, created.ID); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("contradiction error=%v", err)
	}
}

func TestDelegationRecoversAccessDroppedByLegacyProjection(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	initial := sampleExecution(now)
	initial.Delegation = storedDelegationFixture()
	initial.Delegation.Resolved.Settings.Access = "coding"
	initial.Delegation.NativePlan = &model.DelegationNativePlan{Env: []string{"REVIEWED_MODEL=example"}, Argv: []string{"cursor-agent", "--print"}, PromptDelivery: "argv"}
	mutation := contracts.MutationKey{Scope: "execution:delegate", Key: "request-01", InputDigest: hash('a')}
	created, _, err := j.CreateExecution(ctx, initial, mutation)
	if err != nil {
		t.Fatal(err)
	}
	err = j.db.Update(func(tx *bbolt.Tx) error {
		legacy := created
		copy := *legacy.Delegation
		copy.Resolved.Settings.Access = ""
		legacy.Delegation = &copy
		body, e := json.Marshal(legacy)
		if e != nil {
			return e
		}
		return tx.Bucket(bExecutions).Put([]byte(created.ID.String()), body)
	})
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := j.GetExecution(ctx, created.ID)
	if err != nil || recovered.Delegation == nil || recovered.Delegation.Resolved.Settings.Access != "coding" || !reflect.DeepEqual(recovered.Delegation, created.Delegation) {
		t.Fatalf("recovered=%#v error=%v", recovered.Delegation, err)
	}
	err = j.db.Update(func(tx *bbolt.Tx) error {
		bad := created
		copy := *bad.Delegation
		copy.Resolved.Settings.Access = "read_only"
		bad.Delegation = &copy
		body, e := json.Marshal(bad)
		if e != nil {
			return e
		}
		return tx.Bucket(bExecutions).Put([]byte(created.ID.String()), body)
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := j.GetExecution(ctx, created.ID); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("contradiction error=%v", err)
	}
}

func TestDelegationRecoversAutoCompactWindowDroppedByLegacyProjection(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	initial := sampleExecution(now)
	initial.Delegation = storedDelegationFixture()
	initial.Delegation.Resolved.Settings.AutoCompactWindow = "300000"
	mutation := contracts.MutationKey{Scope: "execution:delegate", Key: "request-01", InputDigest: hash('a')}
	created, _, err := j.CreateExecution(ctx, initial, mutation)
	if err != nil {
		t.Fatal(err)
	}
	rewrite := func(window string) {
		t.Helper()
		err := j.db.Update(func(tx *bbolt.Tx) error {
			rewritten := created
			copy := *rewritten.Delegation
			copy.Resolved.Settings.AutoCompactWindow = window
			rewritten.Delegation = &copy
			body, e := json.Marshal(rewritten)
			if e != nil {
				return e
			}
			return tx.Bucket(bExecutions).Put([]byte(created.ID.String()), body)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	rewrite("")
	recovered, err := j.GetExecution(ctx, created.ID)
	if err != nil || recovered.Delegation == nil || recovered.Delegation.Resolved.Settings.AutoCompactWindow != "300000" {
		t.Fatalf("recovered=%#v error=%v", recovered.Delegation, err)
	}
	rewrite("200000")
	if _, err := j.GetExecution(ctx, created.ID); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("contradiction error=%v", err)
	}
}

func TestDelegationRecoversRemoteHandoffContractDroppedByLegacyProjection(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	initial := sampleExecution(now)
	initial.Delegation = storedDelegationFixture()
	initial.Delegation.Resolved.Harness = "codex-cloud"
	initial.Delegation.Resolved.Host = "m1-mac-studio"
	initial.Delegation.NativePlan = nil
	id, _ := ids.ParseExecutionID("exec-abandon-abandon-abandon-abandon-abandon-aisle")
	host, _ := ids.ParseHostID("host-yard-total-plastic-uncover-drip-angry")
	initial.Delegation.RemotePlan = &model.DelegationRemotePlan{
		Host:             "m1-mac-studio",
		SSHDestination:   "m1-mac-studio",
		OriginHostID:     host,
		ExecutionID:      id,
		HandoffContract:  "default",
		ProgressReminder: true,
	}
	mutation := contracts.MutationKey{Scope: "execution:delegate", Key: "remote-handoff-01", InputDigest: hash('b')}
	created, _, err := j.CreateExecution(ctx, initial, mutation)
	if err != nil {
		t.Fatal(err)
	}
	rewrite := func(contract string) {
		t.Helper()
		err := j.db.Update(func(tx *bbolt.Tx) error {
			rewritten := created
			binding := *rewritten.Delegation
			remote := *binding.RemotePlan
			remote.HandoffContract = contract
			remote.ProgressReminder = false
			binding.RemotePlan = &remote
			rewritten.Delegation = &binding
			body, e := json.Marshal(rewritten)
			if e != nil {
				return e
			}
			return tx.Bucket(bExecutions).Put([]byte(created.ID.String()), body)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	rewrite("")
	recovered, err := j.GetExecution(ctx, created.ID)
	if err != nil || recovered.Delegation == nil || recovered.Delegation.RemotePlan == nil || recovered.Delegation.RemotePlan.HandoffContract != "default" || !recovered.Delegation.RemotePlan.ProgressReminder {
		t.Fatalf("GetExecution recovered=%#v error=%v", recovered.Delegation, err)
	}
	byMutation, ok, err := j.GetExecutionByMutation(ctx, mutation)
	if err != nil || !ok || byMutation.Delegation == nil || byMutation.Delegation.RemotePlan == nil || byMutation.Delegation.RemotePlan.HandoffContract != "default" {
		t.Fatalf("GetExecutionByMutation recovered=%#v ok=%v error=%v", byMutation.Delegation, ok, err)
	}
	rewrite("none")
	if _, err := j.GetExecution(ctx, created.ID); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("contradiction error=%v", err)
	}
}

func TestCleanupRemovesDelegationIdempotencySnapshot(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	initial := sampleExecution(now)
	initial.Delegation = storedDelegationFixture()
	terminal := now.Add(time.Second)
	initial.State = model.StateCompleted
	initial.Liveness = model.LivenessExited
	initial.TerminalAt = &terminal
	created, _, err := j.CreateExecution(ctx, initial, contracts.MutationKey{Scope: "execution:delegate", Key: "request-01", InputDigest: hash('a')})
	if err != nil {
		t.Fatal(err)
	}
	cutoff := now.Add(time.Hour)
	opts := CleanupOptions{IncludeUnreconciled: true}
	plan, err := j.PlanCleanup(ctx, cutoff, opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := j.ApplyCleanup(ctx, cutoff, plan.PlanDigest, opts); err != nil {
		t.Fatal(err)
	}
	err = j.db.View(func(tx *bbolt.Tx) error {
		if tx.Bucket(bIdempotency).Get([]byte(delegationBindingScope+"\x00"+created.ID.String())) != nil {
			t.Fatal("delegation snapshot retained after cleanup")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestDelegationRecoversContinuationDroppedByLegacyProjection(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	initial := sampleExecution(now)
	initial.Delegation = storedDelegationFixture()
	initial.Delegation.Continuation = &model.FollowUpContinuation{Mode: "carry_forward", PriorResult: &model.CarryForwardResult{Source: "assistant", SHA256: hash('c'), Bytes: 20}}
	created, _, err := j.CreateExecution(ctx, initial, contracts.MutationKey{})
	if err != nil {
		t.Fatal(err)
	}
	for _, contradictory := range []bool{false, true} {
		err = j.db.Update(func(tx *bbolt.Tx) error {
			projection := created
			binding := *projection.Delegation
			binding.Continuation = nil
			if contradictory {
				binding.Continuation = &model.FollowUpContinuation{Mode: "native", NativeSessionReused: true}
			}
			projection.Delegation = &binding
			body, err := json.Marshal(projection)
			if err != nil {
				return err
			}
			return tx.Bucket(bExecutions).Put([]byte(created.ID.String()), body)
		})
		if err != nil {
			t.Fatal(err)
		}
		recovered, err := j.GetExecution(ctx, created.ID)
		if contradictory {
			if !errors.Is(err, ErrCorrupt) {
				t.Fatalf("conflicting provenance err=%v", err)
			}
		} else if err != nil || !reflect.DeepEqual(recovered.Delegation, created.Delegation) {
			t.Fatalf("recovered=%#v err=%v", recovered.Delegation, err)
		}
	}
}

func TestRemoteBindingSurvivesLegacyProjectionRewrite(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	initial := sampleExecution(now)
	initial.Delegation = storedDelegationFixture()
	id, _ := ids.ParseExecutionID("exec-abandon-abandon-abandon-abandon-abandon-aisle")
	host, _ := ids.ParseHostID("host-yard-total-plastic-uncover-drip-angry")
	initial.Delegation.RemotePlan = &model.DelegationRemotePlan{Host: initial.Delegation.Resolved.Host, SSHDestination: "operator@studio", ExecutionID: id, OriginHostID: host}
	mutation := contracts.MutationKey{Scope: "execution:delegate", Key: "remote-request", InputDigest: hash('a')}
	created, _, err := j.CreateExecution(ctx, initial, mutation)
	if err != nil {
		t.Fatal(err)
	}
	err = j.db.Update(func(tx *bbolt.Tx) error {
		legacy := created
		binding := *legacy.Delegation
		binding.RemotePlan = nil
		legacy.Delegation = &binding
		body, err := json.Marshal(legacy)
		if err != nil {
			return err
		}
		return tx.Bucket(bExecutions).Put([]byte(created.ID.String()), body)
	})
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := j.GetExecution(ctx, created.ID)
	if err != nil || !reflect.DeepEqual(recovered.Delegation, created.Delegation) {
		t.Fatalf("recovered=%+v err=%v", recovered, err)
	}
	replay, found, err := j.GetExecutionByMutation(ctx, mutation)
	if err != nil || !found || replay.Delegation.RemotePlan.SSHDestination != "operator@studio" {
		t.Fatalf("replay=%+v found=%v err=%v", replay, found, err)
	}
}
