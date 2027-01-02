package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/adapter"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/store"
	"github.com/Git-on-my-level/agentctl/internal/supervisor"
)

func TestSupervisorOrphansOnlyProvenGoneStaleNativeLaunch(t *testing.T) {
	for _, scenario := range []string{"gone", "alive", "unproven", "lease", "legacy", "recent", "renewed", "owner_missing", "clock_shift_legacy", "owner_alive", "owner_gone", "owner_unproven", "pending"} {
		t.Run(scenario, func(t *testing.T) {
			world := seedReconcileWorld(t)
			row := world.gone
			row.OwnerLaunch = &model.LaunchIdentity{PID: 9999, StartedAt: world.now.Add(-30 * time.Minute)}
			j, err := store.Open(world.path, store.Options{})
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "pending":
				row.State = model.StateStarting
				row.SourceBindings = nil
				row.Launch = nil
				row.OwnerLaunch = nil
			case "owner_missing", "clock_shift_legacy":
				// Even an apparently pre-boot wall-clock launch must not
				// substitute for a missing collector identity.
				row.Launch.StartedAt = world.now.Add(-24 * time.Hour)
				row.OwnerLaunch = nil
			case "owner_alive", "owner_gone", "owner_unproven":
				row.Launch.StartedAt = world.now.Add(-10 * time.Minute)
				row.OwnerLaunch = &model.LaunchIdentity{PID: 9999, StartedAt: world.now.Add(-30 * time.Minute)}
			case "legacy":
				row.Launch = nil
				row.OwnerLaunch = nil
			case "recent":
				row.Observation.ObservedAt = world.now.Add(-time.Minute)
				row.UpdatedAt = row.Observation.ObservedAt
			case "lease":
				seconds := 30
				row.Liveness = model.LivenessAlive
				row.Observation = model.Observation{Source: model.ObservationNativeStream, Integrity: model.IntegrityVerified, ObservedAt: world.now, FreshForSeconds: &seconds}
			}
			row, err = j.UpdateExecution(context.Background(), row, row.Revision)
			j.Close()
			if err != nil {
				t.Fatal(err)
			}
			var out, stderr bytes.Buffer
			a := testApp(&out, &stderr)
			a.now = func() time.Time { return world.now }
			proofCalls := 0
			a.processProof = func(identity processIdentity) processProof {
				proofCalls++
				if identity.PID == 9999 {
					return processProof{Gone: scenario == "gone" || scenario == "renewed" || scenario == "owner_gone", Alive: scenario == "owner_alive", Proof: "owner_proof"}
				}
				if scenario == "renewed" {
					// The proof must run outside the journal lock, and progress
					// committed during it must prevent orphaning the old revision.
					writer, err := store.Open(world.path, store.Options{LockTimeout: time.Millisecond})
					if err != nil {
						t.Fatal(err)
					}
					row.UpdatedAt = world.now
					row.Observation.ObservedAt = world.now
					row, err = writer.UpdateExecution(context.Background(), row, row.Revision)
					writer.Close()
					if err != nil {
						t.Fatal(err)
					}
				}
				gone := scenario == "gone" || scenario == "renewed" || scenario == "owner_alive" || scenario == "owner_gone" || scenario == "owner_unproven"
				return processProof{Gone: gone, Alive: scenario == "alive", Proof: "pid_absent"}
			}
			bridge := pathSupervisorExecutions{path: world.path, app: a}
			if scenario == "pending" {
				var result supervisor.ProbeResult
				result, err = bridge.Reprobe(context.Background(), supervisor.Execution{ID: row.ID.String()})
				if !result.AlreadyApplied {
					t.Fatal("pending admission was sent to an unavailable native status route")
				}
			} else {
				_, _, err = bridge.probeNativeOwner(context.Background(), row.ID.String())
			}
			if err != nil {
				t.Fatal(err)
			}
			reader, err := store.Open(world.path, store.Options{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			current, err := reader.GetExecution(context.Background(), row.ID)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "gone" || scenario == "owner_gone" {
				if current.State != model.StateOrphaned {
					t.Fatalf("state=%s", current.State)
				}
				outcome, err := reader.GetOutcome(context.Background(), row.ID)
				if err != nil || outcome.Failure == nil || outcome.Failure.Code != "owner_lost" {
					t.Fatalf("outcome=%+v err=%v", outcome, err)
				}
			} else if current.Revision != row.Revision || current.State != row.State {
				t.Fatalf("mutated %s: %+v", scenario, current)
			}
			if (scenario == "lease" || scenario == "legacy" || scenario == "recent" || scenario == "pending" || scenario == "owner_missing" || scenario == "clock_shift_legacy") && proofCalls != 0 {
				t.Fatalf("unnecessary kernel probe for %s", scenario)
			}
		})
	}
}

func TestUnfinishedNativeStart(t *testing.T) {
	for _, scenario := range []string{"gone", "owner_alive", "child_alive", "unknown", "expired", "fresh", "unreadable", "claimed"} {
		t.Run(scenario, func(t *testing.T) {
			w := seedReconcileWorld(t)
			e := w.gone
			child := e.Launch
			e.State = model.StateStarting
			e.Launch, e.SourceBindings, e.StartedAt = nil, nil, nil
			e.Liveness = model.LivenessUnknown
			owner := &model.LaunchIdentity{PID: 9999, StartedAt: w.now.Add(-50 * time.Hour)}
			if scenario == "fresh" {
				e.Observation.ObservedAt = w.now
			}
			if scenario == "claimed" {
				claim := "detached_worker_claimed"
				e.SourceState = &claim
			}
			if scenario != "expired" && scenario != "fresh" && scenario != "claimed" {
				e.OwnerLaunch = owner
				e.Admission = &model.ProviderAdmission{Bucket: "opencode", Priority: "interactive", Phase: "granted", GrantedAt: &e.Observation.ObservedAt}
				dir := filepath.Join(filepath.Dir(w.path), "launch-leases")
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				data, err := json.Marshal(map[string]any{"owner": owner, "child": child})
				if err != nil {
					t.Fatal(err)
				}
				if scenario == "unreadable" {
					data = []byte("{")
				}
				if err := os.WriteFile(filepath.Join(dir, e.ID.String()+".json"), data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			ctx := context.Background()
			j, err := store.Open(w.path, store.Options{})
			if err != nil {
				t.Fatal(err)
			}
			e, err = j.UpdateExecution(ctx, e, e.Revision)
			j.Close()
			if err != nil {
				t.Fatal(err)
			}
			a := testApp(&bytes.Buffer{}, &bytes.Buffer{})
			a.now = func() time.Time { return w.now }
			a.processProof = func(id processIdentity) processProof {
				if !id.exactStart || id.StartedAt.IsZero() {
					t.Fatal("missing exact start")
				}
				if scenario == "unknown" {
					return processProof{}
				}
				alive := scenario == "child_alive" && id.PID == child.PID || scenario == "owner_alive" && id.PID == owner.PID
				return processProof{Gone: !alive, Alive: alive, Proof: "test"}
			}
			bridge := pathSupervisorExecutions{app: a, path: w.path}
			result, handled, err := bridge.probeNativeOwner(ctx, e.ID.String())
			if err != nil || !handled || !result.AlreadyApplied {
				t.Fatalf("probe=%+v handled=%v err=%v", result, handled, err)
			}
			j, err = store.Open(w.path, store.Options{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			defer j.Close()
			current, err := j.GetExecution(ctx, e.ID)
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]string{"gone": "owner_lost", "expired": "launch_never_recorded"}[scenario]
			if want == "" {
				if current.Revision != e.Revision {
					t.Fatalf("unexpected change: %s", current.State)
				}
				return
			}
			outcome, err := j.GetOutcome(ctx, e.ID)
			if err != nil || current.State != model.StateOrphaned || outcome.Failure == nil || outcome.Failure.Code != want {
				t.Fatalf("state=%s want=%s err=%v", current.State, want, err)
			}
		})
	}
}

func TestLaunchLeasePublication(t *testing.T) {
	if queuedNativeOwnerLaunch(os.Getpid()) == nil {
		t.Skip("kernel launch identity unavailable")
	}
	w := seedReconcileWorld(t)
	path := launchLeasePath(w.path, w.gone.ID)
	req := adapter.LaunchRequest{}
	guardNativeStart(&req, path)
	if err := req.BeforeStart(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := req.OnStarted(os.Getpid()); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("lease: %v %v", info, err)
	}
	data, err := os.ReadFile(path)
	var l launchLease
	if err != nil || json.Unmarshal(data, &l) != nil || l.Child == nil || l.Owner == nil || l.Child.PID != os.Getpid() || l.Owner.StartedAt.IsZero() {
		t.Fatalf("lease content %s err=%v", data, err)
	}
}

func TestOwnedWriteCancel(t *testing.T) {
	w := seedReconcileWorld(t)
	j, err := store.Open(w.path, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	a := testApp(&bytes.Buffer{}, &bytes.Buffer{})
	start := time.Now()
	_, _, problem := a.openExecutionWriteOwnedContext(ctx, common{journalPath: w.path}, w.gone.ID)
	if problem == nil || problem.Code != output.CodeTimeout || time.Since(start) > time.Second {
		t.Fatalf("cancel did not bound open: %v", problem)
	}
}

func TestLaunchLeaseEarlyExit(t *testing.T) {
	if queuedNativeOwnerLaunch(os.Getpid()) == nil {
		t.Skip("kernel launch identity unavailable")
	}
	w := seedReconcileWorld(t)
	e := w.gone
	e.State, e.SourceBindings, e.StartedAt, e.Launch = model.StateStarting, nil, nil, nil
	req := adapter.LaunchRequest{}
	guardNativeStart(&req, launchLeasePath(w.path, e.ID))
	if err := req.BeforeStart(context.Background()); err != nil {
		t.Fatal(err)
	}
	gone := func(id processIdentity) processProof { return processProof{Gone: true} }
	if reason, _ := lostStart(w.path, e, w.now, gone); reason != "" {
		t.Fatal("unconfirmed launch was recovered")
	}
	pid := model.MaxLaunchPID
	if obs := queuedProcessStart(pid); obs.present || obs.err != nil {
		t.Skip("no absent process fixture")
	}
	if err := req.OnStarted(pid); err != nil {
		t.Fatal(err)
	}
	if reason, _ := lostStart(w.path, e, w.now, gone); reason != reconcileOwnerLost {
		t.Fatalf("early exit: %q", reason)
	}
}
