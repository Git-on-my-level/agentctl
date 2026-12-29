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

	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/store"
	"github.com/Git-on-my-level/agentctl/internal/testutil"
)

func TestLinuxLegacyProofAbsentReusedAliveAndHidepid(t *testing.T) {
	btime := int64(1700000000)
	recordedStart := time.Unix(btime+1000, 0).UTC()
	id := processIdentity{PID: 4242, StartedAt: recordedStart}
	sameNS := func() (uint64, error) { return 4026532353, nil }
	badNS := func() (uint64, error) { return 0, errors.New("inherited procfs") }
	procStat := []byte("cpu  1 2 3 4\nbtime 1700000000\n")

	t.Run("absent_with_visible_procfs", func(t *testing.T) {
		read := func(path string) ([]byte, error) {
			if path == "/proc/1/stat" {
				return procStatLine(1, 0, 10), nil
			}
			return nil, os.ErrNotExist
		}
		proof := linuxProof(id, read, sameNS)
		if !proof.Gone || proof.Alive || proof.Proof != "pid_absent" {
			t.Fatalf("expected pid_absent, got %+v", proof)
		}
	})

	t.Run("absent_under_hidepid_is_unproven", func(t *testing.T) {
		read := func(string) ([]byte, error) { return nil, os.ErrNotExist }
		proof := linuxProof(id, read, sameNS)
		if proof.Gone || proof.Alive || proof.Proof != "unproven" {
			t.Fatalf("expected unproven under hidepid, got %+v", proof)
		}
	})

	t.Run("absent_with_unvalidated_namespace_is_unproven", func(t *testing.T) {
		read := func(path string) ([]byte, error) {
			if path == "/proc/1/stat" {
				return procStatLine(1, 0, 10), nil
			}
			return nil, os.ErrNotExist
		}
		proof := linuxProof(id, read, badNS)
		if proof.Gone || proof.Alive || proof.Proof != "unproven" {
			t.Fatalf("expected unproven when namespace fails, got %+v", proof)
		}
	})

	t.Run("reused_pid_detected_by_start_time", func(t *testing.T) {
		reusedTicks := int64((1000 + 60) * 100)
		read := func(path string) ([]byte, error) {
			switch path {
			case "/proc/4242/stat":
				return procStatLine(4242, 1, reusedTicks), nil
			case "/proc/stat":
				return procStat, nil
			default:
				return nil, os.ErrNotExist
			}
		}
		proof := linuxProof(id, read, sameNS)
		if !proof.Gone || proof.Alive || !proof.Present || proof.Proof != "pid_reused" {
			t.Fatalf("expected pid_reused, got %+v", proof)
		}
	})

	t.Run("alive_pid_within_tolerance", func(t *testing.T) {
		aliveTicks := int64((1000 + 1) * 100)
		read := func(path string) ([]byte, error) {
			switch path {
			case "/proc/4242/stat":
				return procStatLine(4242, 1, aliveTicks), nil
			case "/proc/stat":
				return procStat, nil
			default:
				return nil, os.ErrNotExist
			}
		}
		proof := linuxProof(id, read, sameNS)
		if !proof.Alive || proof.Gone || !proof.Present || proof.Proof != "pid_alive" {
			t.Fatalf("expected pid_alive, got %+v", proof)
		}
	})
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
