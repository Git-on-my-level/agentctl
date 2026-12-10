package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"go.etcd.io/bbolt"
)

// boundExecution creates a delegated-style execution: a source binding, a
// caller binding and a request key, as nearly every delegated run carries.
func boundExecution(t *testing.T, j *Journal, createdAt time.Time, key string, terminal bool) model.Execution {
	t.Helper()
	ctx := context.Background()
	alias, err := ids.New(ids.TypeSource)
	if err != nil {
		t.Fatal(err)
	}
	opaque := "issue-" + key
	initial := sampleExecution(createdAt)
	initial.CreatedAt, initial.UpdatedAt = createdAt, createdAt
	initial.Observation.ObservedAt = createdAt
	initial.Capabilities.NegotiatedAt = createdAt
	initial.SourceBindings = []model.SourceBinding{{Kind: "multica_issue", AliasID: alias, Fingerprint: hash('f'), OpaqueID: &opaque}}
	initial.Caller = &model.ExecutionCaller{Harness: model.CallerCodex, Provenance: model.CallerDeclared}
	mutation := contracts.MutationKey{Scope: "execution:run", Key: key, InputDigest: hash('a')}
	created, _, err := j.CreateExecution(ctx, initial, mutation)
	if err != nil {
		t.Fatal(err)
	}
	if !terminal {
		return created
	}
	return terminalize(t, j, created, createdAt.Add(time.Minute))
}

func terminalize(t *testing.T, j *Journal, execution model.Execution, terminalAt time.Time) model.Execution {
	t.Helper()
	ctx := context.Background()
	next := execution
	next.State, next.Liveness = model.StateCompleted, model.LivenessExited
	next.TerminalAt, next.UpdatedAt = &terminalAt, terminalAt
	next.Observation.ObservedAt = terminalAt
	text := "bound result " + execution.ID.String()
	outcome := model.Outcome{SchemaVersion: model.SchemaVersion, ExecutionID: execution.ID, Revision: 1, State: model.StateCompleted, Availability: model.OutcomeStored, RecordedAt: terminalAt, Source: execution.Adapter, ResultRef: "agentctl://" + execution.OriginHostID.String() + "/" + execution.ID.String(), Content: &model.OutcomeContent{MediaType: "text/plain", Text: text, Preview: text, Bytes: len(text), SHA256: sha256Text(text)}}
	key, projection := semanticEvent(t, execution.Adapter, map[string]any{"bound": execution.ID.String()})
	state := model.StateCompleted
	event := model.Event{ExecutionID: execution.ID, Authority: execution.Authority, Adapter: execution.Adapter, Ordering: model.OrderingObservation, Kind: model.EventTerminal, State: &state, ObservedAt: terminalAt, DedupeKey: key, DedupeVersion: 1, Payload: map[string]any{"result_available": true}}
	stored, _, _, _, err := j.CommitTerminalOutcome(ctx, next, execution.Revision, outcome, event, projection)
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

// journalMentions lists every bucket/key whose key or value names id, plus
// whether each idempotency hit is a replay tombstone.
func journalMentions(t *testing.T, path string, id ids.ExecutionID) (others []string, tombstones int) {
	t.Helper()
	j, err := Open(path, Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	needle := []byte(id.String())
	var walk func(name string, b *bbolt.Bucket) error
	walk = func(name string, b *bbolt.Bucket) error {
		return b.ForEach(func(k, v []byte) error {
			if v == nil {
				if bytes.Contains(k, needle) {
					others = append(others, name+"/"+string(k)+"/")
				}
				return walk(name+"/"+string(k), b.Bucket(k))
			}
			if !bytes.Contains(k, needle) && !bytes.Contains(v, needle) {
				return nil
			}
			if name == string(bIdempotency) {
				var record struct {
					ObjectType string `json:"object_type"`
					ObjectID   string `json:"object_id"`
				}
				if json.Unmarshal(v, &record) == nil && record.ObjectType == expiredExecutionObject && record.ObjectID == id.String() {
					tombstones++
					return nil
				}
			}
			others = append(others, name+"/"+string(k))
			return nil
		})
	}
	if err := j.db.View(func(tx *bbolt.Tx) error {
		return tx.ForEach(func(name []byte, b *bbolt.Bucket) error { return walk(string(name), b) })
	}); err != nil {
		t.Fatal(err)
	}
	return others, tombstones
}

// #169: delegated executions carry source bindings and request keys. Past the
// cutoff, automatic retention must reap them like manual cleanup, while every
// execution that is active, recent, unacknowledged or explicitly pinned stays.
func TestAutomaticRetentionReapsExpiredBoundExecutionsOnly(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	cutoff := now.Add(-14 * 24 * time.Hour)
	old := now.Add(-30 * 24 * time.Hour)

	expired := boundExecution(t, j, old, "expired", true)
	recent := boundExecution(t, j, now.Add(-2*24*time.Hour), "recent", true)
	active := boundExecution(t, j, old, "active", false)
	unacknowledged := boundExecution(t, j, old, "unacknowledged", true)
	pinned := boundExecution(t, j, old, "pinned", true)
	for _, e := range []model.Execution{expired, recent, pinned} {
		if _, _, err := j.AcknowledgeExecution(ctx, e.ID, AcknowledgementResult); err != nil {
			t.Fatal(err)
		}
	}
	if err := j.ProtectANXRun(ctx, pinned.ID); err != nil {
		t.Fatal(err)
	}
	path := j.path
	j.Close()

	plan, err := cleanupForPath(path).Plan(ctx, cutoff, CleanupOptions{automatic: true, Limit: 16})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range plan.Protected {
		for _, reason := range p.Reasons {
			if reason == "authority_binding" || reason == "request_key_replay" {
				t.Fatalf("automatic plan still protects %s for %s", reason, p.ExecutionID)
			}
		}
	}
	if !containsReason(planReasons(plan, pinned.ID), "anx_run_link") {
		t.Fatalf("pinned reasons = %v", planReasons(plan, pinned.ID))
	}

	cleanup := cleanupForPath(path)
	total := 0
	for i := 0; i < 8; i++ {
		progress, err := cleanup.MaintainNext(ctx, cutoff, &MaintenanceCursor{})
		if err != nil {
			t.Fatal(err)
		}
		total += progress.Executions
		if progress.Batches == 0 {
			break
		}
	}
	if total != 1 {
		t.Fatalf("automatic retention deleted %d executions, want only the expired bound one", total)
	}

	read, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, kept := range []model.Execution{recent, active, unacknowledged, pinned} {
		if _, err := read.GetExecution(ctx, kept.ID); err != nil {
			t.Fatalf("protected execution %s deleted: %v", kept.ID, err)
		}
	}
	if _, err := read.GetExecution(ctx, expired.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired bound execution retained: %v", err)
	}
	// Replays of retained work still return the original execution.
	for _, kept := range []struct {
		e   model.Execution
		key string
	}{{recent, "recent"}, {active, "active"}, {unacknowledged, "unacknowledged"}, {pinned, "pinned"}} {
		replay, found, err := read.GetExecutionByMutation(ctx, contracts.MutationKey{Scope: "execution:run", Key: kept.key, InputDigest: hash('a')})
		if err != nil || !found || replay.ID != kept.e.ID {
			t.Fatalf("replay of %s = %+v %v %v", kept.key, replay.ID, found, err)
		}
	}
	if _, _, err := read.CreateExecution(ctx, sampleExecution(now), contracts.MutationKey{Scope: "execution:run", Key: "expired", InputDigest: hash('a')}); !errors.Is(err, ErrReplayExpired) {
		t.Fatalf("expired request key relaunched work: %v", err)
	}
	read.Close()

	others, tombstones := journalMentions(t, path, expired.ID)
	if len(others) != 0 || tombstones != 1 {
		t.Fatalf("dangling references to reaped execution: %v (tombstones=%d)", others, tombstones)
	}
}

func sha256Text(text string) string {
	sum := sha256.Sum256([]byte(text))
	return "sha256:" + hex.EncodeToString(sum[:])
}
