//go:build !windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/store"
)

// Journal contention is an explicit retryable outcome, including during a
// lost-receipt recovery while the owner commits its result. Exercise identical
// keyed retries rather than bypassing the journal or inventing a new task.
func retryLifecycleJournalBusy(invoke func() (int, string)) (int, string) {
	code, out := invoke()
	for attempt := 0; attempt < 4 && code == 6 && strings.Contains(out, `"diagnostic_code":"journal_busy"`); attempt++ {
		time.Sleep(time.Duration(20<<attempt) * time.Millisecond)
		code, out = invoke()
	}
	return code, out
}

func TestDetachedQueuedWorkerCrashBeforeClaim(t *testing.T) {
	testDetachedQueuedWorkerCrashBeforeClaim(t, false)
}

func TestDetachedQueuedWorkerWithoutIdentityExpires(t *testing.T) {
	testDetachedQueuedWorkerCrashBeforeClaim(t, true)
}

func testDetachedQueuedWorkerCrashBeforeClaim(t *testing.T, missingIdentity bool) {
	t.Helper()
	recoveries := []string{"reconcile", "supervisor"}
	if !missingIdentity {
		recoveries = append(recoveries, "orphan-if-gone")
	}
	for _, recovery := range recoveries {
		t.Run(recovery, func(t *testing.T) {
			f, _ := admissionFixture(t, true, "90s")
			var stdout, stderr bytes.Buffer
			a := testApp(&stdout, &stderr)
			if missingIdentity {
				a.queuedWorkerOwner = func(int) *model.LaunchIdentity { return nil }
				a.processProof = func(processIdentity) processProof {
					t.Fatal("unrecorded identity was passed to the process prover")
					return processProof{}
				}
			}
			a.stdin = strings.NewReader("private queued task")
			var workerPID int
			a.startDetachedWorker = func(cmd *exec.Cmd) error {
				// Consume the launch payload and then crash before claiming the row.
				cmd.Path, cmd.Args = "/bin/sh", []string{"sh", "-c", "cat >/dev/null && kill -KILL $$"}
				if err := cmd.Start(); err != nil {
					return err
				}
				workerPID = cmd.Process.Pid
				return nil
			}
			ctx := context.Background()
			args := []string{"--config", f.config, "--journal", f.journal}
			if code := a.run(ctx, append(args, "delegate", "--cwd", f.root, "--request-file", f.request, "--prompt-stdin", "--detach")); code != 0 {
				t.Fatalf("delegate exit=%d %s", code, stdout.String())
			}
			if missingIdentity && !strings.Contains(stdout.String(), `"code":"admission_identity_unavailable"`) {
				t.Fatalf("missing identity warning: %s", stdout.String())
			}
			id, err := ids.ParseExecutionID(resultID(t, stdout.String()))
			if err != nil {
				t.Fatal(err)
			}
			journal := scopedJournal{path: f.journal}
			row, err := journal.GetExecution(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			identity, ok := recordedLaunch(row)
			wantIdentity := !missingIdentity
			if !row.ProviderQueued() || row.SourceState != nil || row.Launch != nil ||
				ok != wantIdentity || ok && identity.PID != workerPID {
				t.Fatalf("queued admission lost preflight worker identity: %+v, proof identity=%+v", row, identity)
			}
			if !missingIdentity {
				// Receipt EOF may arrive just before the parent's Wait reaps the worker.
				for until := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
					if proof := inspectProcess(identity); proof.Gone {
						break
					} else if time.Now().After(until) {
						t.Fatalf("worker exit unproven: %+v", proof)
					}
				}
			}
			now := row.Observation.ObservedAt
			a.now = func() time.Time { return now }
			recoverRow := func(reason string) {
				t.Helper()
				if recovery == "orphan-if-gone" {
					stdout.Reset()
					stderr.Reset()
					if code := a.run(ctx, append(args, "cancel", id.String(), "--orphan-if-gone")); code != 0 {
						t.Fatalf("repair exit=%d %s %s", code, stdout.String(), stderr.String())
					}
					return
				}
				if recovery == "reconcile" {
					world := reconcileWorld{path: f.journal}
					report := world.apply(t, &reconcileTestApp{app: a}, &stdout, "--stale-after", "1m")
					if reason == "" && report.Orphan.Count != 0 || reason != "" &&
						(report.Orphan.Count != 1 || report.Orphan.Executions[0].ID != id || report.Orphan.Executions[0].Reason != reason) {
						t.Fatalf("unexpected reconciliation report: %+v", report.Orphan)
					}
					if reason == reconcileQueueLeaseExpired && (strings.Contains(stdout.String(), `"pid":`) ||
						strings.Contains(stdout.String(), `"recorded_started_at":`)) {
						t.Fatalf("unrecorded owner reported process identity: %s", stdout.String())
					}
					return
				}
				bridge := pathSupervisorExecutions{path: f.journal, app: a}
				if _, handled, err := bridge.probeNativeOwner(ctx, id.String()); err != nil || !handled {
					t.Fatalf("supervisor handled=%v err=%v", handled, err)
				}
			}
			reason := reconcileOwnerLost
			if missingIdentity {
				if row.Observation.FreshForSeconds == nil {
					t.Fatal("queued row has no observation window")
				}
				now = now.Add(time.Duration(*row.Observation.FreshForSeconds)*time.Second + nativeRunnerHeartbeatEvery + queuedWorkerStartupBudget(row.Adapter))
				recoverRow("")
				fresh, err := journal.GetExecution(ctx, id)
				if err != nil || fresh.Revision != row.Revision || !fresh.ProviderQueued() {
					t.Fatalf("row settled before its lease expired: %+v err=%v", fresh, err)
				}
				now = now.Add(time.Second)
				reason = reconcileQueueLeaseExpired
			} else {
				now = now.Add(queuedWorkerStartupBudget(row.Adapter) + 10*time.Minute)
			}
			// Exercise the same --content error channel used by omi-panel.
			checkReplay := func(want bool) {
				t.Helper()
				stdout.Reset()
				stderr.Reset()
				a.inlineErrors = false
				a.stdin = strings.NewReader("private queued task")
				code := a.run(ctx, append(args, "delegate", "--cwd", f.root, "--request-file", f.request, "--prompt-stdin", "--wait", "--content", "--explain"))
				var doc output.ErrorDocument
				if code != 13 || stdout.Len() != 0 || json.Unmarshal(stderr.Bytes(), &doc) != nil ||
					doc.Error == nil || doc.Error.Code != output.CodeExecutionUnknown || doc.Error.Details["execution_id"] != id.String() ||
					(doc.Error.Details["replayed"] == true) != want || (doc.Error.Details["reused"] == true) != want {
					t.Fatalf("want replay=%v exit=%d stdout=%s stderr=%s", want, code, stdout.String(), stderr.String())
				}
			}
			checkReplay(false) // Lease expired, still queued.
			recoverRow(reason)
			row, err = journal.GetExecution(ctx, id)
			if err != nil || row.State != model.StateOrphaned || row.Admission == nil || row.Admission.Phase != "aborted" || row.Admission.Position != 0 {
				t.Fatalf("dead worker left admission unsettled: %+v err=%v", row, err)
			}
			reader := openReconcileJournal(t, f.journal)
			outcome, err := reader.GetOutcome(ctx, id)
			reader.Close()
			if err != nil || outcome.Failure == nil || outcome.Failure.Code != reason {
				t.Fatalf("missing %s outcome: %+v err=%v", reason, outcome, err)
			}
			checkReplay(!missingIdentity)
			if missingIdentity {
				return
			}
			if failedResultReplay(row, false) {
				t.Fatal("first observation marked as replay")
			}
			granted := *row.Admission
			granted.GrantedAt = &now
			row.Admission = &granted
			if failedResultReplay(row, true) {
				t.Fatal("owner loss after grant marked as replay")
			}
			request, err := os.ReadFile(f.request)
			if err != nil {
				t.Fatal(err)
			}
			next := bytes.Replace(request, []byte("test-work-1"), []byte("test-work-1-r1"), 1)
			if err := os.WriteFile(f.request, next, 0600); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				code, out := f.invoke("private queued task", "--wait", "--content")
				if code != 0 || !strings.Contains(out, "fixture answer") || f.launches(t) != 1 {
					t.Fatalf("fresh key exit=%d output=%s", code, out)
				}
			}
		})
	}
}

func TestDetachedQueuedWorkerClaimSurvivesHeartbeatCutoff(t *testing.T) {
	f, _ := admissionFixture(t, true, "90s")
	binary := filepath.Join(t.TempDir(), "agentctl")
	if out, err := exec.Command("go", "build", "-tags", "agentctl_test_idle", "-trimpath", "-buildvcs=false", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	a.stdin = strings.NewReader("private queued task")
	a.startDetachedWorker = func(cmd *exec.Cmd) error {
		cmd.Path = binary
		cmd.Env = append(cmd.Env, "AGENTCTL_UPDATE_MODE=off")
		return cmd.Start()
	}
	journal := scopedJournal{path: f.journal}
	var reserved model.Execution
	a.queuedWorkerOwner = func(int) *model.LaunchIdentity {
		rows, err := journal.ListExecutions(ctx, false)
		if err != nil || len(rows) != 1 || !rows[0].ProviderQueued() || rows[0].SourceState != nil {
			t.Errorf("expected an unclaimed queue: %+v err=%v", rows, err)
			return nil
		}
		reserved = rows[0]
		// The worker is waiting for its launch payload. Advance the recovery
		// clock to simulate a claim delayed past the former 40-second cutoff.
		var recoveryOut, recoveryErr bytes.Buffer
		recovery := testApp(&recoveryOut, &recoveryErr)
		recovery.now = func() time.Time { return reserved.Observation.ObservedAt.Add(45 * time.Second) }
		bridge := pathSupervisorExecutions{path: f.journal, app: recovery}
		if result, handled, err := bridge.probeNativeOwner(ctx, reserved.ID.String()); err != nil || !handled || result.Revision != reserved.Revision {
			t.Errorf("supervisor settled a worker within its claim budget: %+v handled=%v err=%v", result, handled, err)
		}
		return nil
	}
	args := []string{"--config", f.config, "--journal", f.journal}
	if code := a.run(ctx, append(args, "delegate", "--cwd", f.root, "--request-file", f.request, "--prompt-stdin", "--timeout", "5s", "--detach")); code != 0 {
		t.Fatalf("delegate exit=%d %s", code, stdout.String())
	}
	if resultID(t, stdout.String()) != reserved.ID.String() {
		t.Fatalf("worker did not claim its original reservation: %s", stdout.String())
	}
	stdout.Reset()
	if code := a.run(ctx, append(args, "await", reserved.ID.String(), "--content", "--timeout", "8s")); code != 0 || stdout.String() != "fixture answer" {
		t.Fatalf("await exit=%d %s", code, stdout.String())
	}
	current, err := journal.GetExecution(ctx, reserved.ID)
	if err != nil || current.State != model.StateCompleted || current.Admission == nil || current.Admission.Phase != "granted" {
		t.Fatalf("late claim did not launch: %+v err=%v", current, err)
	}
}

func TestDetachedQueuedWorkerClaimsAfterBucketDisabled(t *testing.T) {
	f, _ := admissionFixture(t, true, "90s")
	binary := filepath.Join(t.TempDir(), "agentctl")
	if out, err := exec.Command("go", "build", "-tags", "agentctl_test_idle", "-trimpath", "-buildvcs=false", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	journal := scopedJournal{path: f.journal}
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	a.stdin = strings.NewReader("private queued task")
	a.queuedWorkerOwner = func(int) *model.LaunchIdentity { return nil }
	var reserved model.Execution
	var disabledAt time.Time
	a.startDetachedWorker = func(cmd *exec.Cmd) error {
		rows, err := journal.ListExecutions(ctx, false)
		if err != nil || len(rows) != 1 || !rows[0].ProviderQueued() || rows[0].DeadlineAt != nil {
			t.Fatalf("expected one queued reservation before worker start: %+v err=%v", rows, err)
		}
		reserved = rows[0]
		cfg, err := config.Load(f.config)
		if err != nil {
			return err
		}
		buckets := cfg.Profiles["test"].Admission.Buckets
		bucket := buckets["morph"]
		enabled := false
		bucket.Enabled = &enabled
		buckets["morph"] = bucket
		data, err := json.Marshal(cfg)
		if err != nil {
			return err
		}
		if err := os.WriteFile(f.config, data, 0600); err != nil {
			return err
		}
		disabledAt = time.Now().UTC()
		cmd.Path = binary
		cmd.Env = append(cmd.Env, "AGENTCTL_UPDATE_MODE=off")
		return cmd.Start()
	}
	args := []string{"--config", f.config, "--journal", f.journal}
	if code := a.run(ctx, append(args, "delegate", "--cwd", f.root, "--request-file", f.request,
		"--prompt-stdin", "--timeout", "5s", "--detach")); code != 0 {
		t.Fatalf("delegate exit=%d %s", code, stdout.String())
	}
	if resultID(t, stdout.String()) != reserved.ID.String() || !strings.Contains(stdout.String(), `"code":"admission_identity_unavailable"`) {
		t.Fatalf("worker did not launch from its original reservation with a warning: %s", stdout.String())
	}
	stdout.Reset()
	if code := a.run(ctx, append(args, "await", reserved.ID.String(), "--content", "--timeout", "8s")); code != 0 || stdout.String() != "fixture answer" {
		t.Fatalf("await exit=%d %s", code, stdout.String())
	}
	row, err := journal.GetExecution(ctx, reserved.ID)
	if err != nil || row.State != model.StateCompleted || row.Admission == nil || row.Admission.Phase != "disabled" ||
		row.DeadlineAt == nil || row.Admission.GrantedAt == nil || row.Admission.GrantedAt.Before(disabledAt) ||
		row.DeadlineAt.Sub(*row.Admission.GrantedAt) != 5*time.Second {
		t.Fatalf("disabled claim should set the deadline from claim time: %+v err=%v", row, err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(f.journal), "admission")); !os.IsNotExist(err) {
		t.Fatalf("disabled launch created admission slot state: %v", err)
	}
	if launches := f.launches(t); launches != 1 {
		t.Fatalf("native launches=%d", launches)
	}
}

func TestDetachedLifecycleThroughBuiltBinary(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "agentctl")
	if out, err := exec.Command("go", "build", "-tags", "agentctl_test_idle", "-trimpath", "-buildvcs=false", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	for _, harness := range []string{"cursor", "zcode", "claude-code", "codex", "omp"} {
		t.Run(harness, func(t *testing.T) {
			f := newDelegateFixture(t, "")
			release := filepath.Join(f.root, "release")
			result := delegateSuccessScript
			nativeModel := "cursor-grok-4.6-high"
			if harness == "zcode" {
				nativeModel = "zai/glm-5.3"
				result = `printf '%s\n' '{"sessionId":"sess_fixture","turnId":"turn_fixture","response":"verified answer","projection":{"status":"idle"}}'`
			}
			if harness == "claude-code" {
				nativeModel = "test-claude"
			}
			if harness == "codex" {
				nativeModel = "gpt-test"
				result = `thread_id='550e8400-e29b-41d4-a716-446655440012'
codex_home="${CODEX_HOME:-$HOME/.codex}"
rollout="$codex_home/sessions/2026/11/25/rollout-2026-11-25T00-00-00-00000000-$thread_id.jsonl"
mkdir -p "$(dirname "$rollout")"
printf '%s\n' "{\"type\":\"session_meta\",\"payload\":{\"id\":\"$thread_id\"}}" > "$rollout"
printf '%s\n' "{\"type\":\"thread.started\",\"thread_id\":\"$thread_id\"}"
sleep 0.05
printf '%s\n' '{"type":"response_item","payload":{"type":"message","role":"assistant","content":[]}}' >> "$rollout"
printf '%s\n' "{\"type\":\"item.completed\",\"thread_id\":\"$thread_id\",\"item\":{\"id\":\"item-1\",\"type\":\"agent_message\",\"text\":\"verified answer\"}}" "{\"type\":\"turn.completed\",\"thread_id\":\"$thread_id\"}"`
			}
			if harness == "omp" {
				nativeModel = "fixture/model"
				result = `printf '%s\n' '{"type":"session","version":3,"id":"omp-fixture"}' '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"verified answer"}],"stopReason":"stop"}}' '{"type":"agent_end","messages":[{"role":"assistant","content":[{"type":"text","text":"verified answer"}],"stopReason":"stop"}]}'`
			}

			cfg := config.Config{SchemaVersion: 1, DefaultProfile: "test", Profiles: map[string]config.Profile{"test": {
				Adapters:         map[string]config.Adapter{harness: {Executable: filepath.Join(f.root, "cursor-agent")}},
				AgentPreferences: &config.AgentPreferences{Mode: "advisory", Preferred: []config.AgentPreference{{Agent: harness, Family: "test", Model: nativeModel}}},
			}}}
			data, _ := json.Marshal(cfg)
			if err := os.WriteFile(f.config, data, 0600); err != nil {
				t.Fatal(err)
			}
			f.selectRequest(t, `{"family":"test"}`)
			// The executable represents an explicitly configured account wrapper. Its
			// name need not match the harness, and account environment must survive.
			script := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 2026.09.10; exit 0; fi\necho launch >> '" + f.count + "'\n[ \"$TEST_LIFECYCLE_ACCOUNT\" = second ] || exit 17\nwhile [ ! -f '" + release + "' ]; do sleep 0.05; done\n" + result + "\n"
			if err := os.WriteFile(filepath.Join(f.root, "cursor-agent"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			scratch := filepath.Join(f.root, "scratch")
			os.Mkdir(scratch, 0700)
			promptFile := filepath.Join(scratch, "task.md")
			if err := os.WriteFile(promptFile, []byte("private-detached-task"), 0600); err != nil {
				t.Fatal(err)
			}
			receipt := filepath.Join(f.root, "receipt.json")
			args := []string{"-c", `"$@" > "$TEST_LIFECYCLE_RECEIPT" && sleep 30`, "parent", binary, "--config", f.config, "--journal", f.journal, "delegate", "--cwd", f.root, "--request-file", f.request, "--prompt-file", promptFile, "--detach", "--timeout", "10s"}
			parent := exec.Command("/bin/sh", args...)
			parent.Env = append(os.Environ(), "TEST_LIFECYCLE_RECEIPT="+receipt, "TEST_LIFECYCLE_ACCOUNT=second", "AGENTCTL_UPDATE_MODE=off", "AGENTCTL_CALLER_PROVIDER=claude", "AGENTCTL_CALLER_NATIVE_SESSION_ID=detached-parent-session")
			if harness == "codex" {
				home := filepath.Join(f.root, "home")
				codexHome := filepath.Join(home, ".codex")
				if err := os.MkdirAll(codexHome, 0o700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("HOME", home)
				parent.Env = append(os.Environ(), "TEST_LIFECYCLE_RECEIPT="+receipt, "TEST_LIFECYCLE_ACCOUNT=second", "AGENTCTL_UPDATE_MODE=off", "AGENTCTL_CALLER_PROVIDER=claude", "AGENTCTL_CALLER_NATIVE_SESSION_ID=detached-parent-session")
			}
			parent.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := parent.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = syscall.Kill(-parent.Process.Pid, syscall.SIGKILL); _ = parent.Wait() }()
			t.Cleanup(func() { _ = os.WriteFile(release, nil, 0600) })
			var doc struct {
				OK     bool            `json:"ok"`
				Result model.Execution `json:"result"`
			}
			deadline := time.Now().Add(10 * time.Second)
			for {
				body, _ := os.ReadFile(receipt)
				if json.Unmarshal(body, &doc) == nil && doc.OK && !doc.Result.ID.IsZero() {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("receipt missing: %s", body)
				}
				time.Sleep(20 * time.Millisecond)
			}
			if doc.Result.State.Terminal() {
				t.Fatalf("receipt claimed completion: %+v", doc.Result)
			}
			if doc.Result.CallerIdentity == nil || doc.Result.CallerIdentity.Provider != "claude" {
				t.Fatalf("detached admission lost caller: %+v", doc.Result.CallerIdentity)
			}
			// Kill the caller's entire process group, then wipe only the prompt source.
			if err := syscall.Kill(-parent.Process.Pid, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(scratch); err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			for i := 0; i < 3; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					code, out := retryLifecycleJournalBusy(func() (int, string) { return f.invoke("private-detached-task", "--detach", "--timeout", "10s") })
					if code != 0 || !strings.Contains(out, doc.Result.ID.String()) || !strings.Contains(out, `"reused":true`) {
						t.Errorf("replay %d %s", code, out)
					}
				}()
			}
			wg.Wait()
			// Observer timeout does not cancel the owner or acknowledge collection.
			short := exec.Command(binary, "--journal", f.journal, "await", doc.Result.ID.String(), "--content", "--timeout", "1ms")
			if out, err := short.CombinedOutput(); err == nil || !bytes.Contains(out, []byte(`"code":"timeout"`)) {
				t.Fatalf("observer timeout %v %s", err, out)
			}
			if err := os.WriteFile(release, nil, 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			await := exec.CommandContext(ctx, binary, "--journal", f.journal, "await", doc.Result.ID.String(), "--content", "--timeout", "8s")
			await.Env = append(os.Environ(), "AGENTCTL_UPDATE_MODE=off")
			if out, err := await.CombinedOutput(); err != nil || string(out) != "verified answer" {
				t.Fatalf("await %v %s", err, out)
			}
			launches, _ := os.ReadFile(f.count)
			if strings.Count(string(launches), "launch") != 1 {
				t.Fatalf("replay launched again: %s", launches)
			}
			journal, _ := os.ReadFile(f.journal)
			if bytes.Contains(journal, []byte("private-detached-task")) || bytes.Contains(journal, []byte("detached-parent-session")) {
				t.Fatal("prompt leaked into journal")
			}
		})
	}

	t.Run("opencode_recovery", func(t *testing.T) {
		f := automaticOpenCodeFixture(t, "es")
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		launch := exec.CommandContext(ctx, binary, "--config", f.config, "--journal", f.journal, "delegate", "--cwd", f.root,
			"--request-file", f.request, "--prompt-stdin", "--detach", "--timeout", "10s")
		launch.Env = append(os.Environ(), "AGENTCTL_UPDATE_MODE=off")
		launch.Stdin = strings.NewReader("private-original-task")
		out, err := launch.CombinedOutput()
		if err != nil {
			t.Fatalf("OpenCode admission: %v %s", err, out)
		}
		id := resultID(t, string(out))
		await := exec.CommandContext(ctx, binary, "--journal", f.journal, "await", id, "--timeout", "10s")
		if out, err = await.CombinedOutput(); err != nil {
			t.Fatalf("detached recovery: %v %s", err, out)
		}
		chain := openCodeChain(t, string(out))
		if len(chain) != 2 || chain[0].String() != id || f.launches(t) != 2 {
			t.Fatalf("detached chain: %s", out)
		}
		// These synthetic children can report their actual parent directly.
		// Host procfs visibility may prevent agentctl from attesting owner
		// identity for a real detached process on Linux runners.
		pids, err := os.ReadFile(filepath.Join(f.root, "owner-pids"))
		if err != nil {
			t.Fatal(err)
		}
		owners := strings.Fields(string(pids))
		if len(owners) != 2 || owners[0] != owners[1] || owners[0] == "1" {
			t.Fatalf("successor changed owner: %q", pids)
		}
	})

	t.Run("codex-cloud", func(t *testing.T) {
		f := cloudFixture(t, "codex-cloud", "git@github.com:owner/project", "cat > cloud-stdin\nsleep 1\n"+codexCloudJSONL, false)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		launch := exec.CommandContext(ctx, binary, "--config", f.config, "--journal", f.journal, "delegate", "--cwd", f.root,
			"--request-json", string(mustRead(t, f.request)), "--prompt-stdin", "--detach", "--timeout", "10s")
		launch.Env = append(os.Environ(), "AGENTCTL_UPDATE_MODE=off")
		launch.Stdin = strings.NewReader("private cloud task")
		out, err := launch.CombinedOutput()
		if err != nil {
			t.Fatalf("cloud admission: %v %s", err, out)
		}
		if !bytes.Contains(out, []byte(`"handoff_contract":"default"`)) {
			t.Fatalf("detached admission omitted the contract needed for SSH replay: %s", out)
		}
		assertCloudActions(t, string(out), "<thread-id>")
		id := resultID(t, string(out))
		code, owners := f.command(t, "", "workspace", "owners", "--path", f.root)
		if code != 0 || strings.Contains(owners, id) || !strings.Contains(owners, `"evidence_complete":true`) {
			t.Fatalf("cloud workspace owners: %d %s", code, owners)
		}
		code, receipt := f.command(t, "", "await", id, "--timeout", "10s")
		if code != 0 || !strings.Contains(receipt, `"session_id":"`+codexCloudThread+`"`) || strings.Contains(receipt, "PRIVATE ANSWER") {
			t.Fatalf("cloud receipt: %d %s", code, receipt)
		}
		if got := string(mustRead(t, filepath.Join(f.root, "cloud-stdin"))); got != "private cloud task"+codexCloudHandoffFooter {
			t.Fatalf("detached stdin = %q", got)
		}
		if code, answer := f.command(t, "", "await", id, "--content", "--timeout", "10s"); code != 0 || answer != "PRIVATE ANSWER" {
			t.Fatalf("detached answer: %d %s", code, answer)
		}
	})

	t.Run("devin_acp", func(t *testing.T) {
		f := newDevinACPDelegateFixture(t)
		launch := exec.Command(binary, "--config", f.config, "--journal", f.journal, "delegate", "--cwd", f.root, "--request-file", f.request, "--prompt-stdin", "--detach", "--timeout", "5s")
		launch.Env = append(os.Environ(), "AGENTCTL_UPDATE_MODE=off", "ACP_FIXTURE_MODE=normal")
		launch.Stdin = strings.NewReader("private-acp-detached-prompt")
		out, err := launch.CombinedOutput()
		if err != nil {
			t.Fatalf("ACP admission: %v %s", err, out)
		}
		id := resultID(t, string(out))
		await := exec.Command(binary, "--journal", f.journal, "await", id, "--content", "--timeout", "6s")
		await.Env = append(os.Environ(), "AGENTCTL_UPDATE_MODE=off")
		if out, err := await.CombinedOutput(); err != nil || string(out) != "Hello world" {
			t.Fatalf("ACP result: %v %s", err, out)
		}
		journal, err := os.ReadFile(f.journal)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(journal, []byte("private-acp-detached-prompt")) {
			t.Fatal("ACP prompt leaked")
		}
	})

	t.Run("lost_receipt_before_launch", func(t *testing.T) {
		f := newDelegateFixture(t, delegateSuccessScript)
		ready := filepath.Join(f.root, "probe-ready")
		release := filepath.Join(f.root, "probe-release")
		// The parent now preflights before durable admission. Hold only the
		// worker's probe (the journal already exists), then lose its receipt.
		script := "#!/bin/sh\nif [ \"$1\" = --version ]; then if [ -f '" + f.journal + "' ]; then touch '" + ready + "'; while [ ! -f '" + release + "' ]; do sleep 0.05; done; fi; echo 2026.09.10; exit 0; fi\necho launch >> '" + f.count + "'\n" + delegateSuccessScript + "\n"
		os.WriteFile(filepath.Join(f.root, "cursor-agent"), []byte(script), 0700)
		parent := exec.Command(binary, "--config", f.config, "--journal", f.journal, "delegate", "--cwd", f.root, "--request-file", f.request, "--prompt-stdin", "--detach", "--timeout", "10s")
		parent.Stdin = strings.NewReader("lost-receipt-task")
		parent.Env = append(os.Environ(), "AGENTCTL_UPDATE_MODE=off")
		pipe, err := parent.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := parent.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = parent.Process.Kill(); _ = parent.Wait(); _ = os.WriteFile(release, nil, 0600) }()
		deadline := time.Now().Add(10 * time.Second)
		for {
			if _, err := os.Stat(ready); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("worker never reached probe")
			}
			time.Sleep(20 * time.Millisecond)
		}
		journal, err := store.Open(f.journal, store.Options{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		admitted, err := journal.ListExecutions(context.Background(), false)
		journal.Close()
		if err != nil || len(admitted) != 1 || admitted[0].State != model.StateStarting {
			t.Fatalf("missing durable admission before worker probe: %v %v", admitted, err)
		}
		pipe.Close()
		parent.Process.Kill()
		os.WriteFile(release, nil, 0600)
		// With SIGPIPE ignored, the orphaned owner completes after receipt delivery
		// fails. Same-key replay recovers it and never starts another native child.
		for {
			if data, _ := os.ReadFile(f.count); len(data) > 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("lost receipt killed worker")
			}
			time.Sleep(20 * time.Millisecond)
		}
		code, out := retryLifecycleJournalBusy(func() (int, string) { return f.invoke("lost-receipt-task", "--wait", "--content", "--timeout", "10s") })
		if code != 0 || out != "verified answer" {
			t.Fatalf("recovered %d %s", code, out)
		}
		data, _ := os.ReadFile(f.count)
		if strings.Count(string(data), "launch") != 1 {
			t.Fatalf("duplicate launch: %s", data)
		}
	})
}

func TestDetachedWorkerConcurrentAdmissionAndFailure(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "agentctl")
	if out, err := exec.Command("go", "build", "-tags", "agentctl_test_idle", "-trimpath", "-buildvcs=false", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	for _, scenario := range []string{"concurrent", "failed", "deadline", "preflight_failure"} {
		t.Run(scenario, func(t *testing.T) {
			body := delegateSuccessScript
			timeout := "5s"
			if scenario == "failed" {
				body = "exit 19"
			}
			if scenario == "deadline" {
				body = "sleep 30"
				timeout = "1s"
			}
			f := newDelegateFixture(t, body)
			if scenario == "preflight_failure" {
				os.WriteFile(filepath.Join(f.root, "cursor-agent"), []byte("#!/bin/sh\nexit 19\n"), 0700)
			}
			args := []string{"--config", f.config, "--journal", f.journal, "delegate", "--cwd", f.root, "--request-file", f.request, "--prompt-stdin", "--detach", "--timeout", timeout}
			var outputs [3][]byte
			var errs [3]error
			count := 1
			if scenario == "concurrent" {
				count = 3
			}
			var wg sync.WaitGroup
			for i := 0; i < count; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					cmd := exec.Command(binary, args...)
					cmd.Env = append(os.Environ(), "AGENTCTL_UPDATE_MODE=off")
					cmd.Stdin = strings.NewReader("private-concurrent-task")
					outputs[i], errs[i] = cmd.CombinedOutput()
				}(i)
			}
			wg.Wait()
			if scenario == "preflight_failure" {
				if errs[0] == nil || bytes.Contains(outputs[0], []byte("detached_receipt_unknown")) {
					t.Fatalf("preflight %v %s", errs[0], outputs[0])
				}
				if _, err := os.Stat(f.journal); !os.IsNotExist(err) {
					t.Fatalf("preflight created journal: %v", err)
				}
				return
			}
			id := ""
			for i := 0; i < count; i++ {
				var doc struct {
					Result model.Execution `json:"result"`
					Error  struct {
						Code    string `json:"code"`
						Details struct {
							ExecutionID      string `json:"execution_id"`
							TerminalRecorded bool   `json:"terminal_recorded"`
						} `json:"details"`
					} `json:"error"`
				}
				if err := json.Unmarshal(outputs[i], &doc); err != nil {
					t.Fatal(err)
				}
				if scenario == "deadline" && errs[i] != nil {
					// Under load the same one-second execution deadline can
					// expire during worker preflight. It must still return the
					// durable cancelled ID, rather than an ambiguous receipt.
					if doc.Error.Code != "timeout" || !doc.Error.Details.TerminalRecorded {
						t.Fatalf("deadline admission %v %s", errs[i], outputs[i])
					}
					var err error
					doc.Result.ID, err = ids.ParseExecutionID(doc.Error.Details.ExecutionID)
					if err != nil {
						t.Fatal(err)
					}
				} else if errs[i] != nil || doc.Result.ID.IsZero() {
					t.Fatalf("admission %v %s", errs[i], outputs[i])
				}
				if id != "" && id != doc.Result.ID.String() {
					t.Fatal("concurrent callers returned different executions")
				}
				id = doc.Result.ID.String()
			}
			cmd := exec.Command(binary, "--journal", f.journal, "await", id, "--content", "--timeout", "6s")
			cmd.Env = append(os.Environ(), "AGENTCTL_UPDATE_MODE=off")
			out, err := cmd.CombinedOutput()
			switch scenario {
			case "concurrent":
				if err != nil || string(out) != "verified answer" {
					t.Fatalf("%v %s", err, out)
				}
			case "failed":
				if err == nil || !bytes.Contains(out, []byte(`"code":"execution_failed"`)) {
					t.Fatalf("%v %s", err, out)
				}
			case "deadline":
				if err == nil || !bytes.Contains(out, []byte(`"code":"execution_cancelled"`)) {
					t.Fatalf("%v %s", err, out)
				}
			}
			data, _ := os.ReadFile(f.count)
			launches := strings.Count(string(data), "launch")
			if (scenario == "deadline" && launches > 1) || (scenario != "deadline" && launches != 1) {
				t.Fatalf("launches=%s", data)
			}
		})
	}
}

// Cancelling from an invocation other than the detached owner must reach the
// owner, stop the child, and record one terminal outcome.
func TestCancelFromAnotherProcessStopsDetachedOwner(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "agentctl")
	if out, err := exec.Command("go", "build", "-tags", "agentctl_test_idle", "-trimpath", "-buildvcs=false", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	f := newDelegateFixture(t, "")
	pidFile := filepath.Join(f.root, "child.pid")
	script := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 2026.09.10; exit 0; fi\necho $$ > '" + pidFile + "'\nexec sleep 300\n"
	if err := os.WriteFile(filepath.Join(f.root, "cursor-agent"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	promptFile := filepath.Join(f.root, "task.md")
	if err := os.WriteFile(promptFile, []byte("private-task"), 0600); err != nil {
		t.Fatal(err)
	}
	launch := exec.Command(binary, "--output", "json", "--config", f.config, "--journal", f.journal, "delegate", "--cwd", f.root, "--request-file", f.request, "--prompt-file", promptFile, "--detach")
	launch.Env = append(os.Environ(), "AGENTCTL_UPDATE_MODE=off")
	out, err := launch.Output()
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	var doc struct {
		Result model.Execution `json:"result"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	id := doc.Result.ID.String()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if body, _ := os.ReadFile(pidFile); len(bytes.TrimSpace(body)) != 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("native child never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	body, _ := os.ReadFile(pidFile)
	child, err := strconv.Atoi(string(bytes.TrimSpace(body)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })

	invoke := func(args ...string) (int, string) {
		var stdout, stderr bytes.Buffer
		code := testApp(&stdout, &stderr).run(context.Background(), append([]string{"--output", "json", "--config", f.config, "--journal", f.journal}, args...))
		return code, stdout.String() + stderr.String()
	}
	code, cancelled := invoke("cancel", id, "--timeout", "30s")
	if code != 0 || !strings.Contains(cancelled, `"state":"cancelled"`) {
		t.Fatalf("cancel %d %s", code, cancelled)
	}
	if err := syscall.Kill(child, 0); err == nil {
		t.Fatalf("native child %d survived cancellation", child)
	}
	if code, again := invoke("cancel", id); code != 0 || !strings.Contains(again, `"state":"cancelled"`) {
		t.Fatalf("repeat cancel must be idempotent: %d %s", code, again)
	}
	if code, awaited := invoke("await", id, "--timeout", "5s"); code != output.ExitCodeFor(output.CodeExecutionCancelled) {
		t.Fatalf("await %d %s", code, awaited)
	}
	// Terminal journaling precedes owner teardown. Its deferred final
	// reconciliation also opens the journal. Wait without an inspection
	// handle, then count events after teardown so a late duplicate is visible.
	cleanupDeadline := time.Now().Add(5 * time.Second)
	for {
		_, err := os.Stat(cancelSpoolDir(f.journal, doc.Result.ID))
		if os.IsNotExist(err) {
			break
		}
		if err != nil || time.Now().After(cleanupDeadline) {
			t.Fatalf("owner left its cancel spool behind: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	journal, err := store.Open(f.journal, store.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	events, err := journal.ListEvents(context.Background(), doc.Result.ID, contracts.EventQuery{})
	closeErr := journal.Close()
	if err != nil {
		t.Fatal(err)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	terminals := 0
	for _, event := range events {
		if event.Kind == model.EventTerminal {
			terminals++
		}
	}
	if terminals != 1 {
		t.Fatalf("committed %d terminal events", terminals)
	}
}
