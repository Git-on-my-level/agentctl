package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/adapter"
	"github.com/Git-on-my-level/agentctl/internal/admission"
	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
)

func TestNativeApprovalWaitBoundaryAndReset(t *testing.T) {
	start := time.Date(2026, 11, 25, 15, 0, 0, 0, time.UTC)
	since := updateNativeApprovalWait(nil, []adapter.Event{{
		Kind: "attention", State: adapter.StateAttention, SourceState: "permission.required",
		ObservedAt: start, Payload: map[string]any{"attention_kind": "permission"},
	}}, start)
	if since == nil || !since.Equal(start) {
		t.Fatalf("approval wait started at %v, want %v", since, start)
	}
	if nativeApprovalWaitExpired(since, start.Add(nativeApprovalWaitTimeout-time.Nanosecond)) {
		t.Fatal("approval wait expired before the boundary")
	}
	if !nativeApprovalWaitExpired(since, start.Add(nativeApprovalWaitTimeout)) {
		t.Fatal("approval wait did not expire at the 10-minute boundary")
	}
	for _, event := range []adapter.Event{
		{Kind: "health", State: adapter.StateRunning, SourceState: "stderr"},
		{Kind: "health", State: adapter.StateRunning, SourceState: "malformed_output"},
	} {
		got := updateNativeApprovalWait(since, []adapter.Event{event}, start.Add(time.Minute))
		if got == nil || !got.Equal(start) {
			t.Fatalf("unrelated running event %q reset approval timer: %v", event.SourceState, got)
		}
		since = got
	}
	if nativeApprovalWaitExpired(since, start.Add(nativeApprovalWaitTimeout-time.Nanosecond)) {
		t.Fatal("unrelated health events expired approval wait early")
	}
	if !nativeApprovalWaitExpired(since, start.Add(nativeApprovalWaitTimeout)) {
		t.Fatal("unrelated health events moved the exact 10-minute boundary")
	}
	if got := updateNativeApprovalWait(since, []adapter.Event{{Kind: "started", State: adapter.StateRunning, SourceState: "item.started"}}, start.Add(time.Minute)); got != nil {
		t.Fatalf("resolved approval retained timer: %v", got)
	}
	for _, sourceState := range []string{"acp.agent_message", "acp.tool_call"} {
		waiting := updateNativeApprovalWait(nil, []adapter.Event{{
			Kind: "attention", State: adapter.StateAttention, SourceState: "acp.permission_denied",
			ObservedAt: start, Payload: map[string]any{"attention_kind": "permission"},
		}}, start)
		got := updateNativeApprovalWait(waiting, []adapter.Event{{Kind: "progress", State: adapter.StateRunning, SourceState: sourceState}}, start.Add(2*time.Minute))
		if got != nil {
			t.Fatalf("native progress %q did not clear approval timer: %v", sourceState, got)
		}
	}
}

func TestSyntheticDelegateApprovalWatchdog(t *testing.T) {
	root := t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(root, "repo")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	initRepo := exec.Command("git", "init", "--quiet", repo)
	if out, err := initRepo.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	launcher := filepath.Join(root, "codex")
	approvalMarker := filepath.Join(root, "approval-wait")
	launcherPIDMarker := filepath.Join(root, "launcher-pid")
	childPIDMarker := filepath.Join(root, "child-pid")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then
  printf 'codex-cli 0.170.0\n'
  exit 0
fi
printf '%s\n' '{"type":"permission.required","thread_id":"synthetic","message":"approval required"}'
printf 'unrelated background warning\n' >&2
printf '%s\n' "$AGENTCTL_EXECUTION_ID" > "$SYNTHETIC_APPROVAL_MARKER"
printf '%s\n' "$$" > "$SYNTHETIC_LAUNCHER_PID_MARKER"
sleep 30 &
printf '%s\n' "$!" > "$SYNTHETIC_CHILD_PID_MARKER"
wait
`
	if err := os.WriteFile(launcher, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SYNTHETIC_APPROVAL_MARKER", approvalMarker)
	t.Setenv("SYNTHETIC_LAUNCHER_PID_MARKER", launcherPIDMarker)
	t.Setenv("SYNTHETIC_CHILD_PID_MARKER", childPIDMarker)
	configPath := filepath.Join(root, "config.json")
	value := config.Config{
		SchemaVersion: 1, DefaultProfile: "test", Profiles: map[string]config.Profile{"test": {
			Adapters:         map[string]config.Adapter{"codex": {Executable: launcher}},
			AgentPreferences: &config.AgentPreferences{Mode: "advisory", Preferred: []config.AgentPreference{{Agent: "codex", Family: "synthetic", Model: "synthetic-model", Default: true}}},
		}},
	}
	configBytes, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, configBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	requestPath := filepath.Join(root, "request.json")
	if err := os.WriteFile(requestPath, []byte(`{"schema_version":1,"request_key":"approval-watchdog","selector":{"model":"synthetic-model"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(root, "state", "journal.db")
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	var fakeNow atomic.Int64
	a.now = func() time.Time {
		if value := fakeNow.Load(); value != 0 {
			return time.Unix(0, value).UTC()
		}
		return time.Now().UTC()
	}
	a.stdin = strings.NewReader("synthetic delegated task")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	done := make(chan int, 1)
	go func() {
		done <- a.run(ctx, []string{"--output", "json", "--config", configPath, "--journal", journalPath, "delegate", "--cwd", repo, "--request-file", requestPath, "--prompt-stdin", "--wait"})
	}()
	waitForPathOrExit(t, approvalMarker, done)
	waitForPathOrExit(t, launcherPIDMarker, done)
	waitForPathOrExit(t, childPIDMarker, done)
	launcherPID := readTestPID(t, launcherPIDMarker)
	childPID := readTestPID(t, childPIDMarker)
	identifier, err := os.ReadFile(approvalMarker)
	if err != nil {
		t.Fatal(err)
	}
	id, err := ids.ParseExecutionID(strings.TrimSpace(string(identifier)))
	if err != nil {
		t.Fatalf("synthetic execution id: %q: %v", identifier, err)
	}
	attentionAt := waitForAttentionObservation(t, a, journalPath, id)
	waitForSourceEvent(t, a, journalPath, id, "stderr")
	journal, problem := a.openWrite(common{journalPath: journalPath})
	if problem != nil {
		t.Fatal(problem)
	}
	parent, err := journal.GetExecution(ctx, id)
	if err != nil {
		journal.Close()
		t.Fatal(err)
	}
	if parent.Delegation == nil || parent.Delegation.NativePlan == nil || nativeSessionID(parent) == "" {
		journal.Close()
		t.Fatalf("approval-waiting parent is not resumable: %+v", parent)
	}
	child := addExitChild(t, journal, parent, true)
	journal.Close()
	fakeNow.Store(attentionAt.Add(nativeApprovalWaitTimeout - time.Nanosecond).UnixNano())
	select {
	case code := <-done:
		t.Fatalf("delegate exited before the approval boundary: code=%d output=%s stderr=%s", code, stdout.String(), stderr.String())
	case <-time.After(50 * time.Millisecond):
	}
	fakeNow.Store(attentionAt.Add(nativeApprovalWaitTimeout).UnixNano())
	var code int
	select {
	case code = <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("delegate did not terminate at the approval boundary: stdout=%s stderr=%s", stdout.String(), stderr.String())
	}
	if code != output.ExitCodeFor(output.CodeExecutionFailed) {
		t.Fatalf("delegate exit=%d output=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	assertProcessExited(t, launcherPID)
	assertProcessExited(t, childPID)
	if marker, err := os.ReadFile(approvalMarker); err != nil || strings.TrimSpace(string(marker)) != id.String() {
		t.Fatalf("approval timeout admitted a successor: marker=%q err=%v", marker, err)
	}
	if !strings.Contains(stdout.String(), nativeApprovalWaitDiagnostic) || !strings.Contains(stdout.String(), "10 minutes") {
		t.Fatalf("delegate did not return the stable timeout failure: %s", stdout.String())
	}

	stdout.Reset()
	if awaitCode := a.run(ctx, []string{"--output", "json", "--journal", journalPath, "await", id.String()}); awaitCode != output.ExitCodeFor(output.CodeExecutionFailed) || !strings.Contains(stdout.String(), nativeApprovalWaitDiagnostic) {
		t.Fatalf("await did not report parent-visible failure: exit=%d output=%s stderr=%s", awaitCode, stdout.String(), stderr.String())
	}
	stdout.Reset()
	if resultCode := a.run(ctx, []string{"--output", "json", "--journal", journalPath, "result", id.String()}); resultCode != 0 || !strings.Contains(stdout.String(), nativeApprovalWaitDiagnostic) {
		t.Fatalf("result collection lost failure: exit=%d output=%s", resultCode, stdout.String())
	}
	journal, problem = a.openRead(common{journalPath: journalPath})
	if problem != nil {
		t.Fatal(problem)
	}
	defer journal.Close()
	stored, err := journal.GetOutcome(ctx, id)
	if err != nil || stored.State != model.StateFailed || stored.Failure == nil || stored.Failure.Code != nativeApprovalWaitDiagnostic {
		t.Fatalf("stored failure=%+v err=%v", stored, err)
	}
	executions, err := journal.ListExecutions(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, execution := range executions {
		if execution.AutoContinuationOf != nil && *execution.AutoContinuationOf == id {
			t.Fatalf("approval timeout admitted continuation %s", execution.ID)
		}
	}
	failedParent, err := journal.GetExecution(ctx, id)
	if err != nil || failedParent.ChildExitGuard == nil || failedParent.ChildExitGuard.AutoContinue != "parent_interrupted" || failedParent.ChildExitGuard.ContinuationID != nil {
		t.Fatalf("approval timeout child-exit guard=%+v err=%v", failedParent.ChildExitGuard, err)
	}
	if len(failedParent.UncollectedChildren) != 1 || failedParent.UncollectedChildren[0].ID != child.ID {
		t.Fatalf("approval timeout lost outstanding-child evidence: %+v", failedParent.UncollectedChildren)
	}
	collectArgv := failedParent.UncollectedChildren[0].CollectArgv
	if len(collectArgv) == 0 || !strings.Contains(strings.Join(collectArgv, " "), "await") || !strings.Contains(strings.Join(collectArgv, " "), child.ID.String()) {
		t.Fatalf("approval timeout lost explicit collection command: %v", collectArgv)
	}
}

func TestApprovalTimeoutAdmissionSlotDisposition(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("admission child identity is verified on Darwin and Linux")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, tc := range []struct {
		name         string
		waitErr      error
		killBefore   bool
		wantRetained bool
	}{
		{name: "wait error retains live child slot", waitErr: errors.New("wait failed"), wantRetained: true},
		{name: "successful wait releases slot", killBefore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			journalPath := filepath.Join(t.TempDir(), "journal.db")
			bucket := admission.Bucket{Harness: "opencode", Model: "fixture/model", MinWindow: 1, InitialWindow: 1, MaxWindow: 1}
			store := admission.NewWithChildLiveness(journalPath, time.Now, admissionProcessStart, admissionLiveChildStart)
			ownerStart, err := admissionProcessStart(os.Getpid())
			if err != nil || ownerStart == "" {
				t.Fatalf("owner process identity: %q %v", ownerStart, err)
			}
			owner := admission.Owner{PID: os.Getpid(), Start: ownerStart}
			slot := store.Queue("fixture", bucket, "approval-timeout", admission.Background, owner, admission.Owner{}, false)
			if decision, err := slot.Try(ctx, false); err != nil || !decision.Granted {
				t.Fatalf("acquire slot: %+v %v", decision, err)
			}
			child := exec.Command("/bin/sleep", "30")
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if child.ProcessState == nil {
					_ = child.Process.Kill()
					_ = child.Wait()
				}
			}()
			if err := slot.PrepareLaunch(ctx); err != nil {
				t.Fatal(err)
			}
			if err := slot.BindChild(child.Process.Pid); err != nil {
				t.Fatal(err)
			}
			if tc.killBefore {
				if err := child.Process.Kill(); err != nil {
					t.Fatal(err)
				}
				_ = child.Wait()
			}

			settleNativeAdmissionAfterWait(slot, tc.waitErr)
			if tc.waitErr != nil {
				slot.Close() // mirrors the launch owner's deferred Close after cancellation
			}
			contender := store.Queue("fixture", bucket, "contender", admission.Interactive, owner, admission.Owner{}, false)
			defer contender.Close()
			decision, err := contender.Try(ctx, false)
			if err != nil {
				t.Fatal(err)
			}
			if decision.Granted == tc.wantRetained {
				t.Fatalf("slot grant=%t, want retained=%t: %+v", decision.Granted, tc.wantRetained, decision)
			}
		})
	}
}

func readTestPID(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid pid %q: %v", raw, err)
	}
	return pid
}

func assertProcessExited(t *testing.T, pid int) {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		observation := processStart(pid)
		if observation.err == nil && !observation.present {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("process %d remained alive after approval timeout", pid)
}

func waitForAttentionObservation(t *testing.T, a *app, journalPath string, id ids.ExecutionID) time.Time {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		journal, problem := a.openRead(common{journalPath: journalPath})
		if problem == nil {
			events, err := journal.ListEvents(context.Background(), id, contracts.EventQuery{})
			_ = journal.Close()
			if err == nil {
				for _, event := range events {
					if event.State != nil && *event.State == model.StateAttention && !event.ObservedAt.IsZero() {
						return event.ObservedAt
					}
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("native approval attention was not journaled")
	return time.Time{}
}

func waitForSourceEvent(t *testing.T, a *app, journalPath string, id ids.ExecutionID, sourceState string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		journal, problem := a.openRead(common{journalPath: journalPath})
		if problem == nil {
			events, err := journal.ListEvents(context.Background(), id, contracts.EventQuery{})
			_ = journal.Close()
			if err == nil {
				for _, event := range events {
					if event.SourceState != nil && *event.SourceState == sourceState {
						return
					}
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("native event %q was not journaled", sourceState)
}

func TestSyntheticDelegatePreExecutionDenialFailsAndCancels(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(root, "repo")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", "--quiet", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	home := filepath.Join(root, "home")
	codexHome := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(root, "codex")
	startedMarker := filepath.Join(root, "started")
	stoppedMarker := filepath.Join(root, "stopped")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then
  printf 'codex-cli 0.170.0\n'
  exit 0
fi
trap 'printf stopped > "$SYNTHETIC_STOPPED_MARKER"; exit 0' TERM
thread_id='550e8400-e29b-41d4-a716-446655440004'
codex_home="${CODEX_HOME:-$HOME/.codex}"
mkdir -p "$codex_home/sessions/2026/11/25"
rollout="$codex_home/sessions/2026/11/25/rollout-2026-11-25T00-00-00-00000000-$thread_id.jsonl"
printf '%s\n' "{\"type\":\"session_meta\",\"payload\":{\"id\":\"$thread_id\"}}" > "$rollout"
printf '%s\n' "{\"type\":\"thread.started\",\"thread_id\":\"$thread_id\"}"
printf '%s\n' "$AGENTCTL_EXECUTION_ID" > "$SYNTHETIC_STARTED_MARKER"
sleep 0.05
printf '%s\n' '{"type":"response_item","payload":{"type":"function_call","call_id":"call-denied","name":"exec_command","arguments":"{\"cmd\":\"make test\",\"sandbox_permissions\":\"require_escalated\"}"}}' >> "$rollout"
printf '%s\n' '{"type":"response_item","payload":{"type":"function_call_output","call_id":"call-denied","output":"approval policy is Never; reject command — you cannot ask for escalated permissions if the approval policy is Never"}}' >> "$rollout"
printf '%s\n' "{\"type\":\"item.completed\",\"thread_id\":\"$thread_id\",\"item\":{\"id\":\"message-1\",\"type\":\"agent_message\",\"text\":\"I could not run the command: approval policy is Never; reject command.\"}}"
printf '%s\n' "{\"type\":\"turn.completed\",\"thread_id\":\"$thread_id\"}"
while :; do sleep 1; done
`
	if err := os.WriteFile(launcher, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("SYNTHETIC_STARTED_MARKER", startedMarker)
	t.Setenv("SYNTHETIC_STOPPED_MARKER", stoppedMarker)
	configPath := filepath.Join(root, "config.json")
	value := config.Config{
		SchemaVersion: 1, DefaultProfile: "test", Profiles: map[string]config.Profile{"test": {
			Adapters:         map[string]config.Adapter{"codex": {Executable: launcher}},
			Delegation:       &config.DelegationPolicy{UnattendedCodingPermissions: true},
			AgentPreferences: &config.AgentPreferences{Mode: "advisory", Preferred: []config.AgentPreference{{Agent: "codex", Family: "synthetic", Model: "synthetic-model", Default: true}}},
		}},
	}
	configBytes, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, configBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	requestPath := filepath.Join(root, "request.json")
	if err := os.WriteFile(requestPath, []byte(`{"schema_version":1,"request_key":"pre-execution-denial","selector":{"model":"synthetic-model"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(root, "state", "journal.db")
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	a.stdin = strings.NewReader("synthetic delegated task")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	done := make(chan int, 1)
	go func() {
		done <- a.run(ctx, []string{"--output", "json", "--config", configPath, "--journal", journalPath, "delegate", "--cwd", repo, "--request-file", requestPath, "--prompt-stdin", "--wait"})
	}()
	waitForPathOrExit(t, startedMarker, done)
	identifier, err := os.ReadFile(startedMarker)
	if err != nil {
		t.Fatal(err)
	}
	id, err := ids.ParseExecutionID(strings.TrimSpace(string(identifier)))
	if err != nil {
		t.Fatalf("synthetic execution id %q: %v", identifier, err)
	}
	select {
	case code := <-done:
		if code != output.ExitCodeFor(output.CodeExecutionFailed) || !strings.Contains(stdout.String(), nativeCommandDeclinedDiagnostic) {
			t.Fatalf("pre-execution denial exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("pre-execution denial did not cancel promptly: stdout=%s stderr=%s", stdout.String(), stderr.String())
	}
	if _, err := os.Stat(stoppedMarker); err != nil {
		t.Fatalf("native process was not cancelled: %v", err)
	}
	stdout.Reset()
	if code := a.run(ctx, []string{"--output", "json", "--journal", journalPath, "await", id.String()}); code != output.ExitCodeFor(output.CodeExecutionFailed) || !strings.Contains(stdout.String(), nativeCommandDeclinedDiagnostic) {
		t.Fatalf("await did not return pre-execution denial: exit=%d output=%s", code, stdout.String())
	}
	stdout.Reset()
	if code := a.run(ctx, []string{"--output", "json", "--journal", journalPath, "result", id.String()}); code != 0 || !strings.Contains(stdout.String(), nativeCommandDeclinedDiagnostic) {
		t.Fatalf("result did not preserve pre-execution denial: exit=%d output=%s", code, stdout.String())
	}
	journal, problem := a.openRead(common{journalPath: journalPath})
	if problem != nil {
		t.Fatal(problem)
	}
	defer journal.Close()
	stored, err := journal.GetOutcome(ctx, id)
	if err != nil || stored.State != model.StateFailed || stored.Failure == nil || stored.Failure.Code != nativeCommandDeclinedDiagnostic || stored.Failure.Category != "permission" {
		t.Fatalf("stored pre-execution denial=%+v err=%v", stored, err)
	}
}

func waitForPathOrExit(t *testing.T, path string, done <-chan int) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		select {
		case code := <-done:
			t.Fatalf("delegate exited before %s: code=%d", path, code)
		case <-deadline:
			t.Fatalf("timed out waiting for %s", path)
		case <-time.After(10 * time.Millisecond):
		}
	}
}
