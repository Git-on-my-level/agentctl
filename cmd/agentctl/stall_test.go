package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/adapter"
	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/store"
	"github.com/Git-on-my-level/agentctl/internal/supervisor"
	"github.com/Git-on-my-level/agentctl/internal/testutil"
)

func TestLinuxLegacyProofStaysUnprovenUnattendedAndExplicitAbsentProof(t *testing.T) {
	recordedStart := time.Unix(1700001000, 0).UTC()
	id := processIdentity{PID: 4242, StartedAt: recordedStart}
	sameNS := func() (uint64, error) { return 4026532353, nil }
	badNS := func() (uint64, error) { return 0, errors.New("inherited procfs") }

	t.Run("unattended_linuxProof_keeps_legacy_absent_unproven", func(t *testing.T) {
		read := func(path string) ([]byte, error) {
			if path == "/proc/1/stat" {
				return procStatLine(1, 0, 10), nil
			}
			return nil, os.ErrNotExist
		}
		proof := linuxProof(id, read, sameNS)
		if proof.Gone || proof.Alive || proof.Proof != "unproven" {
			t.Fatalf("expected unproven for unattended legacy proof, got %+v", proof)
		}
	})

	t.Run("unattended_linuxProof_keeps_legacy_present_unproven_without_ticks", func(t *testing.T) {
		read := func(path string) ([]byte, error) {
			if path == "/proc/4242/stat" {
				return procStatLine(4242, 1, 999999), nil
			}
			return nil, os.ErrNotExist
		}
		proof := linuxProof(id, read, sameNS)
		if proof.Gone || proof.Alive || proof.Proof != "unproven" {
			t.Fatalf("expected unproven for legacy present row without ticks, got %+v", proof)
		}
	})

	t.Run("legacy_absent_with_visible_procfs", func(t *testing.T) {
		read := func(path string) ([]byte, error) {
			if path == "/proc/1/stat" {
				return procStatLine(1, 0, 10), nil
			}
			return nil, os.ErrNotExist
		}
		proof := linuxLegacyAbsentProof(id, read, sameNS)
		if !proof.Gone || proof.Alive || proof.Proof != "legacy_pid_absent" {
			t.Fatalf("expected legacy_pid_absent, got %+v", proof)
		}
	})

	t.Run("legacy_absent_under_hidepid_is_unproven", func(t *testing.T) {
		read := func(string) ([]byte, error) { return nil, os.ErrNotExist }
		proof := linuxLegacyAbsentProof(id, read, sameNS)
		if proof.Gone || proof.Alive || proof.Proof != "unproven" {
			t.Fatalf("expected unproven under hidepid, got %+v", proof)
		}
	})

	t.Run("legacy_absent_with_unvalidated_namespace_is_unproven", func(t *testing.T) {
		read := func(path string) ([]byte, error) {
			if path == "/proc/1/stat" {
				return procStatLine(1, 0, 10), nil
			}
			return nil, os.ErrNotExist
		}
		proof := linuxLegacyAbsentProof(id, read, badNS)
		if proof.Gone || proof.Alive || proof.Proof != "unproven" {
			t.Fatalf("expected unproven when namespace fails, got %+v", proof)
		}
	})

	t.Run("legacy_present_pid_stays_unproven", func(t *testing.T) {
		read := func(path string) ([]byte, error) {
			if path == "/proc/4242/stat" {
				return procStatLine(4242, 1, 999999), nil
			}
			return nil, os.ErrNotExist
		}
		proof := linuxLegacyAbsentProof(id, read, sameNS)
		if proof.Gone || proof.Alive || !proof.Present || proof.Proof != "unproven" {
			t.Fatalf("expected present+unproven for legacy present PID, got %+v", proof)
		}
	})
}

func TestStallDetectionIgnoresRunnerHeartbeats(t *testing.T) {
	root := testutil.TempDir(t)
	journalPath := filepath.Join(root, "state", "journal.db")
	now := time.Date(2026, 12, 29, 20, 0, 0, 0, time.UTC)
	progressAt := now.Add(-45 * time.Minute)
	heartbeatAt := now.Add(-2 * time.Second)

	id := seedRunningExecution(t, journalPath, "codex", []string{"zhc-meta.heartbeat"}, heartbeatAt, &model.LaunchIdentity{PID: 5555, StartedAt: progressAt, StartTicks: 100, PIDNamespaceIno: 4026532353, ProcfsPIDNamespaceIno: 4026532353}, false)

	// Set ProgressAt to 45m ago while Observation.ObservedAt stays 2s ago (runner lease heartbeat).
	journal, err := store.Open(journalPath, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	exec, err := journal.GetExecution(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	exec.ProgressAt = &progressAt
	exec.Observation.ObservedAt = heartbeatAt
	if _, err := journal.UpdateExecution(context.Background(), exec, exec.Revision); err != nil {
		t.Fatal(err)
	}
	_ = journal.Close()

	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	a.now = func() time.Time { return now }
	a.processProof = func(id processIdentity) processProof {
		return processProof{PID: id.PID, Present: true, Alive: true, Proof: "pid_alive"}
	}

	code := a.run(context.Background(), []string{"--journal", journalPath, "await", id.String(), "--stall-timeout", "30m", "--timeout", "1m"})
	if code != output.ExitCodeFor(output.CodeTimeout) {
		t.Fatalf("expected timeout exit 9 on stalled execution with fresh heartbeat, got %d out=%s err=%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "execution_stalled") {
		t.Fatalf("expected execution_stalled diagnostic, got %s", stdout.String())
	}
}

func seedRunningExecution(t *testing.T, journalPath string, adapterName string, labels []string, observedAt time.Time, launch *model.LaunchIdentity, remote bool) ids.ExecutionID {
	t.Helper()
	journal, err := store.Open(journalPath, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	host, err := journal.HostID(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	started := observedAt
	exec := model.Execution{
		SchemaVersion: model.SchemaVersion,
		OriginHostID:  host,
		Authority:     model.AuthorityNative,
		Adapter:       adapterName,
		Mode:          model.ModeDirect,
		Acquisition:   model.AcquisitionLaunched,
		State:         model.StateRunning,
		Liveness:      model.LivenessAlive,
		Labels:        labels,
		Capabilities: model.CapabilitySnapshot{
			NegotiatedAt:   observedAt,
			AdapterVersion: "0.1.0",
			Items:          []model.CapabilityItem{{Name: "launch", Status: model.CapabilitySupported, Source: "manifest", SemanticsVersion: 1}},
		},
		CreatedAt: observedAt,
		StartedAt: &started,
		UpdatedAt: observedAt,
		Launch:    launch,
		Observation: model.Observation{
			Source:     model.ObservationNativeStream,
			Integrity:  model.IntegrityVerified,
			ObservedAt: observedAt,
		},
	}
	if remote {
		remoteExecID, err := ids.NewExecutionID(ids.CryptoGenerator{})
		if err != nil {
			t.Fatal(err)
		}
		exec.Delegation = &model.DelegationBinding{
			RequestSHA256:       "sha256:0000000000000000000000000000000000000000000000000000000000000001",
			ConfigurationSHA256: "sha256:0000000000000000000000000000000000000000000000000000000000000002",
			Requested:           json.RawMessage(`{"pool":"implement"}`),
			Resolved:            model.DelegationTarget{Harness: "codex", Model: "gpt-6.3-astra", Host: "m1-mac-studio", Authority: model.AuthorityNative},
			RemotePlan: &model.DelegationRemotePlan{
				Host:           "m1-mac-studio",
				SSHDestination: "m1-mac-studio",
				ExecutionID:    remoteExecID,
				OriginHostID:   host,
			},
		}
	}
	created, _, err := journal.CreateExecution(context.Background(), exec, contracts.MutationKey{})
	if err != nil {
		t.Fatal(err)
	}
	return created.ID
}

func TestReconcileOrphansDeadAndReusedAndSkipsCloudWithoutPID(t *testing.T) {
	root := testutil.TempDir(t)
	journalPath := filepath.Join(root, "state", "journal.db")
	now := time.Date(2026, 12, 29, 19, 0, 0, 0, time.UTC)
	stale := now.Add(-2 * time.Hour)

	deadID := seedRunningExecution(t, journalPath, "codex", []string{"zulemi-build.rsvp"}, stale, &model.LaunchIdentity{PID: 1001, StartedAt: stale}, false)
	reusedID := seedRunningExecution(t, journalPath, "claude-code", []string{"zulemi-build.polish"}, stale, &model.LaunchIdentity{PID: 1002, StartedAt: stale}, false)
	aliveID := seedRunningExecution(t, journalPath, "codex", []string{"zhc-meta.live"}, stale, &model.LaunchIdentity{PID: 1003, StartedAt: stale}, false)
	cloudNoPID := seedRunningExecution(t, journalPath, "claude-cloud", []string{"zhc-meta.cloud"}, stale, nil, false)
	remoteID := seedRunningExecution(t, journalPath, "codex", []string{"zhc-meta.remote"}, stale, nil, true)

	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	a.now = func() time.Time { return now }
	a.processProof = func(id processIdentity) processProof {
		switch id.PID {
		case 1001:
			return processProof{PID: id.PID, Proof: "pid_absent", Gone: true}
		case 1002:
			return processProof{PID: id.PID, Present: true, Proof: "pid_reused", Gone: true}
		case 1003:
			return processProof{PID: id.PID, Present: true, Proof: "pid_alive", Alive: true}
		default:
			return processProof{PID: id.PID, Proof: "unproven"}
		}
	}

	code := a.run(context.Background(), []string{"--journal", journalPath, "reconcile", "--plan", "--stale-after", "30m"})
	if code != 0 {
		t.Fatalf("reconcile --plan exit=%d out=%s err=%s", code, stdout.String(), stderr.String())
	}
	var plan struct {
		Result reconcileReport `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &plan); err != nil {
		t.Fatal(err)
	}
	if plan.Result.Orphan.Count != 2 {
		t.Fatalf("expected 2 orphans, got %d (%+v)", plan.Result.Orphan.Count, plan.Result.Orphan.Executions)
	}
	if plan.Result.Unchanged.Alive != 1 {
		t.Fatalf("expected 1 alive, got %d", plan.Result.Unchanged.Alive)
	}
	for _, item := range plan.Result.Orphan.Executions {
		if item.ID == cloudNoPID || item.ID == remoteID || item.ID == aliveID {
			t.Fatalf("falsely orphaned %s", item.ID)
		}
	}

	stdout.Reset()
	code = a.run(context.Background(), []string{"--journal", journalPath, "reconcile", "--apply", "--stale-after", "30m", "--plan-digest", plan.Result.PlanDigest})
	if code != 0 {
		t.Fatalf("reconcile --apply exit=%d out=%s", code, stdout.String())
	}
	journal, err := store.Open(journalPath, store.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	for _, id := range []ids.ExecutionID{deadID, reusedID} {
		got, err := journal.GetExecution(context.Background(), id)
		if err != nil || got.State != model.StateOrphaned {
			t.Fatalf("expected %s orphaned, got state=%v err=%v", id, got.State, err)
		}
	}
	for _, id := range []ids.ExecutionID{aliveID, cloudNoPID, remoteID} {
		got, err := journal.GetExecution(context.Background(), id)
		if err != nil || got.State != model.StateRunning {
			t.Fatalf("expected %s running, got state=%v err=%v", id, got.State, err)
		}
	}
}

func TestAwaitDeadLocalProcessMarksOrphanedAndExits13(t *testing.T) {
	root := testutil.TempDir(t)
	journalPath := filepath.Join(root, "state", "journal.db")
	now := time.Date(2026, 12, 29, 19, 0, 0, 0, time.UTC)
	stale := now.Add(-2 * time.Minute)
	id := seedRunningExecution(t, journalPath, "codex", []string{"zhc-meta.dead"}, stale, &model.LaunchIdentity{PID: 5555, StartedAt: stale}, false)

	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	a.now = func() time.Time { return now }
	a.processProof = func(p processIdentity) processProof {
		return processProof{PID: p.PID, Proof: "pid_absent", Gone: true}
	}

	code := a.run(context.Background(), []string{"--journal", journalPath, "await", id.String(), "--timeout", "10s"})
	if code != output.ExitCodeFor(output.CodeExecutionUnknown) {
		t.Fatalf("expected exit 13, got %d out=%s", code, stdout.String())
	}
	if !strings.Contains(stdout.String(), "execution_process_dead") || !strings.Contains(stdout.String(), "pid_absent") {
		t.Fatalf("missing dead-process diagnostics: %s", stdout.String())
	}

	journal, err := store.Open(journalPath, store.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	got, err := journal.GetExecution(context.Background(), id)
	if err != nil || got.State != model.StateOrphaned {
		t.Fatalf("expected execution marked orphaned in journal, got state=%v err=%v", got.State, err)
	}
}

func TestAwaitStallTimeoutAndRichTimeoutDiagnostics(t *testing.T) {
	root := testutil.TempDir(t)
	journalPath := filepath.Join(root, "state", "journal.db")
	now := time.Now().UTC()

	stalledID := seedRunningExecution(t, journalPath, "codex", []string{"lane.stalled"}, now.Add(-45*time.Minute), &model.LaunchIdentity{PID: 6001, StartedAt: now.Add(-45 * time.Minute)}, false)
	freshID := seedRunningExecution(t, journalPath, "codex", []string{"lane.fresh"}, now.Add(-10*time.Second), &model.LaunchIdentity{PID: 6002, StartedAt: now.Add(-10 * time.Second)}, false)

	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	a.processProof = func(p processIdentity) processProof {
		return processProof{PID: p.PID, Present: true, Proof: "pid_alive", Alive: true}
	}

	code := a.run(context.Background(), []string{"--journal", journalPath, "await", stalledID.String(), "--stall-timeout", "30m", "--timeout", "1h"})
	if code != output.ExitCodeFor(output.CodeTimeout) {
		t.Fatalf("expected exit 9 on stall-timeout, got %d out=%s", code, stdout.String())
	}
	if !strings.Contains(stdout.String(), "execution_stalled") || !strings.Contains(stdout.String(), "stalled") {
		t.Fatalf("expected stall diagnostics: %s", stdout.String())
	}

	stdout.Reset()
	code = a.run(context.Background(), []string{"--journal", journalPath, "await", stalledID.String(), "--timeout", "1ms"})
	if code != output.ExitCodeFor(output.CodeTimeout) {
		t.Fatalf("expected exit 9, got %d out=%s", code, stdout.String())
	}
	if !strings.Contains(stdout.String(), "await deadline elapsed") || !strings.Contains(stdout.String(), "execution_stalled") {
		t.Fatalf("expected stalled timeout message: %s", stdout.String())
	}

	stdout.Reset()
	code = a.run(context.Background(), []string{"--journal", journalPath, "await", freshID.String(), "--timeout", "1ms"})
	if code != output.ExitCodeFor(output.CodeTimeout) {
		t.Fatalf("expected exit 9, got %d out=%s", code, stdout.String())
	}
	if !strings.Contains(stdout.String(), "await deadline elapsed") || !strings.Contains(stdout.String(), "await_timeout_running") {
		t.Fatalf("expected still-running timeout message: %s", stdout.String())
	}
}

func TestSubscribeKindStallAndSupervisorDelivery(t *testing.T) {
	root := testutil.TempDir(t)
	journalPath := filepath.Join(root, "state", "journal.db")
	destination := filepath.Join(root, "events", "stalls.ndjson")
	now := time.Now().UTC()

	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	a.now = func() time.Time { return now }

	code := a.run(context.Background(), []string{"--journal", journalPath, "subscribe", "create", "--label-prefix", "lane.", "--kind", "stall", "--destination", "file", "--target", destination})
	if code != 0 {
		t.Fatalf("subscribe --kind stall failed exit=%d out=%s", code, stdout.String())
	}

	stalledID := seedRunningExecution(t, journalPath, "codex", []string{"lane.worker"}, now.Add(-45*time.Minute), &model.LaunchIdentity{PID: 7001, StartedAt: now.Add(-45 * time.Minute)}, false)
	a.processProof = func(p processIdentity) processProof {
		return processProof{PID: p.PID, Present: true, Proof: "pid_alive", Alive: true}
	}

	stdout.Reset()
	code = a.run(context.Background(), []string{"--journal", journalPath, "supervisor", "run", "--once", "--state-dir", filepath.Join(root, "sup"), "--stall-after", "30m"})
	if code != 0 {
		t.Fatalf("supervisor run --once exit=%d out=%s err=%s", code, stdout.String(), stderr.String())
	}
	raw, err := os.ReadFile(destination)
	if err != nil {
		t.Fatalf("expected delivered stall file: %v (supervisor out=%s)", err, stdout.String())
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], stalledID.String()) || !strings.Contains(lines[0], "\"kind\":\"stall\"") {
		t.Fatalf("unexpected delivered stall payload: %s", string(raw))
	}

	stdout.Reset()
	code = a.run(context.Background(), []string{"--journal", journalPath, "supervisor", "run", "--once", "--state-dir", filepath.Join(root, "sup"), "--stall-after", "30m"})
	if code != 0 {
		t.Fatalf("second supervisor run --once exit=%d out=%s", code, stdout.String())
	}
	raw2, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	lines2 := strings.Split(strings.TrimSpace(string(raw2)), "\n")
	if len(lines2) != 1 {
		t.Fatalf("expected deduplicated stall delivery (1 line), got %d: %s", len(lines2), string(raw2))
	}
}

func TestRepeatedCodexItemUpdatedAdvancesProgress(t *testing.T) {
	ctx := context.Background()
	root := testutil.TempDir(t)
	journalPath := filepath.Join(root, "state", "journal.db")
	start := time.Date(2026, 12, 29, 20, 0, 0, 0, time.UTC)

	journal, err := store.Open(journalPath, store.Options{Clock: func() time.Time { return start }})
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()

	execution, _, err := journal.CreateExecution(ctx, model.Execution{
		Authority:    model.AuthorityNative,
		Mode:         model.ModeDirect,
		Adapter:      "codex",
		Acquisition:  model.AcquisitionLaunched,
		State:        model.StateRunning,
		Liveness:     model.LivenessAlive,
		Capabilities: model.CapabilitySnapshot{NegotiatedAt: start, AdapterVersion: "test"},
		Observation:  model.Observation{Source: model.ObservationNativeStream, Integrity: model.IntegrityVerified, ObservedAt: start},
	}, contracts.MutationKey{})
	if err != nil {
		t.Fatal(err)
	}

	t1 := start.Add(10 * time.Minute)
	execution, err = appendNativeEvent(ctx, journal, execution, adapter.Event{
		Kind:        "progress",
		State:       adapter.StateRunning,
		SourceState: "item.updated",
		Cursor:      "1",
		ObservedAt:  t1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if execution.ProgressAt == nil || !execution.ProgressAt.Equal(t1) {
		t.Fatalf("first item.updated: progress=%v want=%s", execution.ProgressAt, t1)
	}

	t2 := start.Add(25 * time.Minute)
	execution, err = appendNativeEvent(ctx, journal, execution, adapter.Event{
		Kind:        "progress",
		State:       adapter.StateRunning,
		SourceState: "item.updated",
		Cursor:      "2",
		ObservedAt:  t2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if execution.ProgressAt == nil || !execution.ProgressAt.Equal(t2) {
		t.Fatalf("second item.updated: progress=%v want=%s", execution.ProgressAt, t2)
	}
	if age := executionQuietAge(execution, start.Add(35*time.Minute)); age != 10*time.Minute {
		t.Fatalf("quiet age=%s, want 10m (should not falsely stall at 30m)", age)
	}
}

func TestAwaitMulticaHungRefreshBoundedByStallTimeout(t *testing.T) {
	t.Run("already_stalled_without_timeout", func(t *testing.T) {
		root := testutil.TempDir(t)
		journalPath := filepath.Join(root, "state", "journal.db")
		now := time.Now().UTC()
		stalledAt := now.Add(-10 * time.Minute)

		journal, err := store.Open(journalPath, store.Options{})
		if err != nil {
			t.Fatal(err)
		}
		exec, _, err := journal.CreateExecution(context.Background(), model.Execution{
			Authority:    model.AuthorityMultica,
			Mode:         model.ModeMultica,
			Adapter:      "multica",
			Acquisition:  model.AcquisitionLaunched,
			State:        model.StateRunning,
			Liveness:     model.LivenessAlive,
			ProgressAt:   &stalledAt,
			Capabilities: model.CapabilitySnapshot{NegotiatedAt: stalledAt, AdapterVersion: "test"},
			Observation:  model.Observation{Source: model.ObservationDurableOutbox, Integrity: model.IntegrityVerified, ObservedAt: stalledAt},
		}, contracts.MutationKey{})
		if err != nil {
			t.Fatal(err)
		}
		_ = journal.Close()

		var stdout, stderr bytes.Buffer
		a := testApp(&stdout, &stderr)
		a.multicaReprobeTimeout = 80 * time.Millisecond
		a.multicaReprobeFn = func(ctx context.Context, _ common, _ model.Execution) *output.Error {
			<-ctx.Done()
			return output.Wrap(output.CodeRemoteFailure, "hung multica refresh", true, ctx.Err())
		}

		started := time.Now()
		code := a.run(context.Background(), []string{"--journal", journalPath, "await", exec.ID.String(), "--stall-timeout", "5m"})
		elapsed := time.Since(started)
		if code != output.ExitCodeFor(output.CodeTimeout) {
			t.Fatalf("expected timeout exit 9, got %d out=%s err=%s", code, stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String(), "execution_stalled") {
			t.Fatalf("expected execution_stalled diagnostic, got %s", stdout.String())
		}
		if elapsed > 2*time.Second {
			t.Fatalf("hung Multica refresh was not bounded promptly: elapsed=%s", elapsed)
		}
	})

	t.Run("becomes_stalled_during_hung_refresh_without_timeout", func(t *testing.T) {
		root := testutil.TempDir(t)
		journalPath := filepath.Join(root, "state", "journal.db")
		now := time.Now().UTC()

		journal, err := store.Open(journalPath, store.Options{})
		if err != nil {
			t.Fatal(err)
		}
		exec, _, err := journal.CreateExecution(context.Background(), model.Execution{
			Authority:    model.AuthorityMultica,
			Mode:         model.ModeMultica,
			Adapter:      "multica",
			Acquisition:  model.AcquisitionLaunched,
			State:        model.StateRunning,
			Liveness:     model.LivenessAlive,
			ProgressAt:   &now,
			Capabilities: model.CapabilitySnapshot{NegotiatedAt: now, AdapterVersion: "test"},
			Observation:  model.Observation{Source: model.ObservationDurableOutbox, Integrity: model.IntegrityVerified, ObservedAt: now},
		}, contracts.MutationKey{})
		if err != nil {
			t.Fatal(err)
		}
		_ = journal.Close()

		var stdout, stderr bytes.Buffer
		a := testApp(&stdout, &stderr)
		a.multicaReprobeTimeout = 5 * time.Second
		a.multicaReprobeFn = func(ctx context.Context, _ common, _ model.Execution) *output.Error {
			<-ctx.Done()
			return output.Wrap(output.CodeRemoteFailure, "hung multica refresh", true, ctx.Err())
		}

		started := time.Now()
		code := a.run(context.Background(), []string{"--journal", journalPath, "await", exec.ID.String(), "--stall-timeout", "120ms"})
		elapsed := time.Since(started)
		if code != output.ExitCodeFor(output.CodeTimeout) {
			t.Fatalf("expected timeout exit 9, got %d out=%s err=%s", code, stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String(), "execution_stalled") {
			t.Fatalf("expected execution_stalled diagnostic, got %s", stdout.String())
		}
		if elapsed > 2*time.Second {
			t.Fatalf("stall timeout did not bound hung Multica refresh: elapsed=%s", elapsed)
		}
	})
}

func TestAwaitMulticaReloadsCompletionAfterHungRefreshAtStallThreshold(t *testing.T) {
	root := testutil.TempDir(t)
	journalPath := filepath.Join(root, "state", "journal.db")
	now := time.Now().UTC()
	stalledAt := now.Add(-10 * time.Minute)

	journal, err := store.Open(journalPath, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	exec, _, err := journal.CreateExecution(context.Background(), model.Execution{
		Authority:    model.AuthorityMultica,
		Mode:         model.ModeMultica,
		Adapter:      "multica",
		Acquisition:  model.AcquisitionLaunched,
		State:        model.StateRunning,
		Liveness:     model.LivenessAlive,
		ProgressAt:   &stalledAt,
		Capabilities: model.CapabilitySnapshot{NegotiatedAt: stalledAt, AdapterVersion: "test"},
		Observation:  model.Observation{Source: model.ObservationDurableOutbox, Integrity: model.IntegrityVerified, ObservedAt: stalledAt},
	}, contracts.MutationKey{})
	if err != nil {
		t.Fatal(err)
	}
	_ = journal.Close()

	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	a.multicaReprobeTimeout = 80 * time.Millisecond
	a.multicaReprobeFn = func(ctx context.Context, _ common, target model.Execution) *output.Error {
		// Simulate supervisor completing the execution while await's refresh hangs until deadline.
		j, openErr := store.Open(journalPath, store.Options{})
		if openErr == nil {
			if cur, getErr := j.GetExecution(context.Background(), target.ID); getErr == nil {
				doneAt := time.Now().UTC()
				cur.State = model.StateCompleted
				cur.Liveness = model.LivenessExited
				cur.ProgressAt = &doneAt
				cur.TerminalAt = &doneAt
				cur.UpdatedAt = doneAt
				if _, updErr := j.UpdateExecution(context.Background(), cur, cur.Revision); updErr != nil {
					t.Errorf("UpdateExecution err=%v", updErr)
				}
			}
			_ = j.Close()
		}
		<-ctx.Done()
		return output.Wrap(output.CodeRemoteFailure, "hung multica refresh", true, ctx.Err())
	}

	code := a.run(context.Background(), []string{"--journal", journalPath, "await", exec.ID.String(), "--stall-timeout", "5m"})
	if code != 0 {
		t.Fatalf("expected completed exit 0 after reload, got %d out=%s err=%s", code, stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String(), "execution_stalled") {
		t.Fatalf("must not report execution_stalled for concurrently completed execution: %s", stdout.String())
	}
}

func TestAwaitUsesNewerRowAfterDeadProcessProof(t *testing.T) {
	for _, tc := range []struct {
		name         string
		timeout      bool
		progressOnly bool
		stallRecheck bool
	}{
		{name: "poll"},
		{name: "stall_recheck", stallRecheck: true},
		{name: "deadline_completion", timeout: true},
		{name: "deadline_progress", timeout: true, progressOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(testutil.TempDir(t), "state", "journal.db")
			now := time.Date(2026, 12, 29, 20, 0, 0, 0, time.UTC)
			start := now.Add(-10 * time.Minute)
			id := seedRunningExecution(t, path, "codex", nil, start, &model.LaunchIdentity{PID: 5555, StartedAt: start}, false)
			var stdout, stderr bytes.Buffer
			a := testApp(&stdout, &stderr)
			a.now = func() time.Time { return now }
			proofs := 0
			a.processProof = func(identity processIdentity) processProof {
				proofs++
				if tc.progressOnly && proofs == 3 {
					// The locked proof sees the runner alive after its progress update.
					return processProof{PID: identity.PID}
				}
				if tc.timeout && proofs == 1 {
					// Cross the deadline after the ordinary poll, before the timeout recheck.
					now = now.Add(2 * time.Second)
					return processProof{PID: identity.PID}
				}
				// The runner commits between await's initial read and its locked recheck.
				j, err := store.Open(path, store.Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer j.Close()
				current, err := j.GetExecution(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if !tc.progressOnly {
					current.State = model.StateCompleted
					current.Liveness = model.LivenessExited
					current.TerminalAt = &now
				}
				current.UpdatedAt = now
				current.RecordProgress(now)
				if _, err := j.UpdateExecution(ctx, current, current.Revision); err != nil {
					t.Fatal(err)
				}
				if tc.stallRecheck {
					// Only the stall check will reload the completed row.
					return processProof{PID: identity.PID}
				}
				return processProof{PID: identity.PID, Gone: true, Proof: "pid_absent"}
			}
			args := []string{"--journal", path, "await", id.String(), "--stall-timeout", "5m"}
			if tc.timeout {
				args = append(args, "--timeout", "1s")
			}
			code := a.run(ctx, args)
			if tc.progressOnly {
				if code != 9 || !strings.Contains(stdout.String(), "await_timeout_running") {
					t.Fatalf("expected running timeout after progress, got exit %d: %s", code, stdout.String())
				}
			} else if code != 0 || strings.Contains(stdout.String(), "execution_stalled") {
				t.Fatalf("expected completed execution, got exit %d: %s", code, stdout.String())
			}
		})
	}
}

func TestSupervisorStallAfterProbe(t *testing.T) {
	for _, tc := range []struct {
		name              string
		apply             bool
		cancel            bool
		cancelDuringCheck bool
	}{
		{name: "expired_native_probe"},
		{name: "cancelled_probe", cancel: true},
		{name: "failed_apply", apply: true},
		{name: "cancelled_apply", apply: true, cancel: true},
		{name: "cancel_during_stall_check", apply: true, cancelDuringCheck: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			path := filepath.Join(testutil.TempDir(t), "state", "journal.db")
			now := time.Date(2026, 12, 29, 20, 0, 0, 0, time.UTC)
			id := seedRunningExecution(t, path, "codex", nil, now.Add(-time.Hour), nil, false)
			a := testApp(&bytes.Buffer{}, &bytes.Buffer{})
			a.now = func() time.Time {
				if tc.cancelDuringCheck {
					cancel()
				}
				return now
			}
			bridge := pathSupervisorExecutions{path: path, app: a, probeTimeout: time.Nanosecond}
			if tc.cancel {
				cancel()
			}
			var err error
			if tc.cancelDuringCheck {
				err = bridge.ApplyProbe(ctx, id.String(), supervisor.ProbeResult{State: "running", ObservedAt: now})
				if err != nil || ctx.Err() == nil {
					t.Fatalf("expected successful apply followed by cancellation, got %v, context=%v", err, ctx.Err())
				}
			} else if tc.apply {
				err = bridge.ApplyProbe(ctx, id.String(), supervisor.ProbeResult{State: "invalid"})
			} else {
				_, err = bridge.Reprobe(ctx, supervisor.Execution{ID: id.String()})
			}
			if !tc.cancelDuringCheck && err == nil {
				t.Fatal("expected probe failure")
			}
			j, err := store.Open(path, store.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer j.Close()
			_, found, err := j.LatestEventOfKind(context.Background(), id, model.EventStall)
			want := !tc.cancel && !tc.cancelDuringCheck
			if err != nil || found != want {
				t.Fatalf("stall event found=%v, want %v, err=%v", found, want, err)
			}
		})
	}
}

func TestAwaitMulticaCompletionDoesNotEmitStall(t *testing.T) {
	ctx := context.Background()
	root := testutil.TempDir(t)
	path := filepath.Join(root, "state", "journal.db")
	executable := filepath.Join(root, "fake-multica")
	if err := os.WriteFile(executable, []byte(`#!/bin/sh
printf '%s\n' '{"id":"issue-fixture","workspace_id":"workspace-test","status":"done"}'
`), 0700); err != nil {
		t.Fatal(err)
	}
	execution := createMulticaCancelExecution(t, path, false)
	j, err := store.Open(path, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	execution.SourceBindings[0] = testSourceBinding(t, "runtime_executable", ids.TypeSource, executable)
	execution.State = model.StateRunning
	execution.Liveness = model.LivenessAlive
	execution.RecordProgress(execution.Observation.ObservedAt)
	if _, err := j.UpdateExecution(ctx, execution, execution.Revision); err != nil {
		t.Fatal(err)
	}
	_ = j.Close()

	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	if code := a.run(ctx, []string{"--journal", path, "await", execution.ID.String(), "--stall-timeout", "5m"}); code != 0 {
		t.Fatalf("expected completed execution, got exit %d: %s", code, stdout.String())
	}
	j, err = store.Open(path, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if stored, err := j.GetExecution(ctx, execution.ID); err != nil || stored.State != model.StateCompleted {
		t.Fatalf("expected stored state completed, got %v err=%v", stored.State, err)
	}
	if _, found, err := j.LatestEventOfKind(ctx, execution.ID, model.EventStall); err != nil || found {
		t.Fatalf("completion must suppress stall event: found=%v err=%v", found, err)
	}
}
