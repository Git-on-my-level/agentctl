//go:build darwin || linux || freebsd || openbsd || netbsd || dragonfly

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
)

var now = time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

func word(typ ids.Type) ids.ID {
	id, err := ids.FromPayload(typ, 42)
	if err != nil {
		panic(err)
	}
	return id
}

func fixture() (model.Execution, notes) {
	e := model.Execution{
		SchemaVersion: 1, ID: ids.ExecutionID(word(ids.TypeExecution).String()), OriginHostID: ids.HostID(word(ids.TypeHost).String()),
		Revision: 3, Authority: model.AuthorityNative, Mode: model.ModeDirect, Adapter: "codex", Acquisition: model.AcquisitionLaunched,
		State: model.StateRunning, Liveness: model.LivenessAlive, SourceBindings: []model.SourceBinding{}, Supersedes: []ids.ExecutionID{},
		CreatedAt: now.Add(-time.Minute), UpdatedAt: now, Observation: model.Observation{Source: model.ObservationNativeStream, Integrity: model.IntegrityVerified, ObservedAt: now},
		Capabilities: model.CapabilitySnapshot{NegotiatedAt: now, AdapterVersion: "1", Items: []model.CapabilityItem{}},
	}
	n := notes{ExecutionRef: "agentctl://" + e.OriginHostID.String() + "/" + e.ID.String(), Objective: "Verify parser behavior",
		Decisions: []string{"Use the frozen fixture"}, ProofRefs: []string{"git:" + strings.Repeat("a", 40)},
		OpenWork: []string{"Parser tests pending"}, Waiter: "parent-waiter", Deadline: now.Add(time.Hour),
		Remaining: []string{"Compare results with the fixture"}, Restrictions: []string{"Local reads only"}, DeliveryRef: "unknown"}
	return e, n
}

func encode(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func call(t *testing.T, input []byte, want error, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	err := run(args, bytes.NewReader(input), &out, func() time.Time { return now })
	if !errors.Is(err, want) || err != nil && out.Len() != 0 {
		t.Fatalf("%s: got %v, %d output bytes; want %v", args[0], err, out.Len(), want)
	}
	return out.String()
}

func setup(t *testing.T) (string, string, model.Execution, notes) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path, file := filepath.Join(dir, "packet"), filepath.Join(dir, "notes")
	e, n := fixture()
	write(t, file, encode(n))
	return path, file, e, n
}

func TestColdResume(t *testing.T) {
	if os.Getenv("CHECKPOINT_CHILD") == "resume" {
		if err := run([]string{"resume", "packet"}, os.Stdin, os.Stdout, func() time.Time { return now }); err != nil {
			os.Exit(2)
		}
		os.Exit(0)
	}
	path, file, e, n := setup(t)
	e.TaskContract = &model.TaskContract{ObjectiveSummary: "sensitive-canary"}
	status := encode(map[string]any{"ok": true, "schema_version": 1, "result": e, "warnings": []any{},
		"next_actions": []any{map[string]any{"argv": []string{"sensitive-canary"}}}})
	call(t, status, nil, "save", path, file)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	// A new process gets no history, original notes, journal, executable search path or configured home.
	cmd := exec.Command(os.Args[0], "-test.run=^TestColdResume$")
	cmd.Env = []string{"CHECKPOINT_CHILD=resume", "HOME=" + filepath.Dir(path), "PATH="}
	cmd.Dir = filepath.Dir(path)
	cmd.Stdin = bytes.NewReader(encode(e))
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Packet      packet
		Disposition string
		Automatic   *bool `json:"automatic_actions"`
	}
	if json.Unmarshal(out, &got) != nil || got.Automatic == nil || *got.Automatic || got.Disposition != "verify_delivery_do_not_repeat" ||
		!bytes.Equal(encode(got.Packet.Body.Notes), encode(n)) || bytes.Contains(out, []byte("sensitive-canary")) {
		t.Fatal("missing or unsafe handoff")
	}
}

func TestWriteReplayAndConflict(t *testing.T) {
	path, file, e, n := setup(t)
	status := encode(e)
	receipt := call(t, status, nil, "save", path, file)
	original, _ := os.Stat(path)
	if receipt != call(t, status, nil, "save", path, file) || receipt != call(t, nil, nil, "inspect", path) {
		t.Fatal("unstable receipt")
	}
	after, _ := os.Stat(path)
	if !os.SameFile(original, after) || after.Mode().Perm() != 0600 {
		t.Fatal("replaced or exposed on replay")
	}
	old, err := readPacket(path)
	if err != nil {
		t.Fatal(err)
	}
	e.Revision++
	call(t, encode(e), stale, "resume", path)
	call(t, encode(e), conflict, "save", path, file)
	call(t, encode(e), conflict, "save", path, file, "bad")
	call(t, encode(e), nil, "save", path, file, old.Digest)
	current, err := readPacket(path)
	if err != nil || current.Digest == old.Digest {
		t.Fatal("update missing")
	}
	call(t, status, conflict, "save", path, file, current.Digest)
	other := e
	other.Revision++
	other.CreatedAt = other.CreatedAt.Add(-time.Minute)
	call(t, encode(other), conflict, "save", path, file, current.Digest)
	n.Decisions = append(n.Decisions, "Compare revision four")
	write(t, file, encode(n))
	call(t, encode(e), nil, "save", path, file, current.Digest)
	// A terminated writer can leave a private temporary file. Readers ignore it.
	write(t, filepath.Join(filepath.Dir(path), ".checkpoint-partial"), []byte("{"))
	call(t, encode(e), nil, "resume", path)
}

func TestBadInputPreservesPacket(t *testing.T) {
	path, file, e, n := setup(t)
	status := encode(e)
	receipt := call(t, status, nil, "save", path, file)
	for _, bad := range [][]byte{status[:len(status)-1], append(encode(e), '0'), []byte(`{"ok":false}`),
		bytes.Replace(status, []byte(`"revision":3`), []byte(`"revision":4,"revision":3`), 1),
		bytes.Replace(status, []byte(`"terminal_at":null,`), nil, 1),
		bytes.Replace(status, []byte(`"fresh_for_seconds"`), []byte(`"other"`), 1),
		bytes.Replace(status, []byte(`"revision":3`), []byte(`"prompt":"canary","revision":3`), 1),
		bytes.Replace(status, []byte(`"authority":"native"`), []byte(`"authority":"multica"`), 1),
		bytes.Repeat([]byte(" "), 1<<20+1)} {
		call(t, bad, invalid, "save", path, file)
		if receipt != call(t, nil, nil, "inspect", path) {
			t.Fatal("old packet lost")
		}
	}
	for _, bad := range [][]byte{encode(n)[:30], bytes.Replace(encode(n), []byte(`"decisions"`), []byte(`"prompt":"canary","decisions"`), 1),
		bytes.Replace(encode(n), []byte(n.Objective), []byte("Bearer synthetic-canary"), 1),
		bytes.Replace(encode(n), []byte(n.ProofRefs[0]), []byte("main"), 1),
		bytes.Replace(encode(n), []byte("unknown"), []byte("confirmed"), 1),
		bytes.Replace(encode(n), []byte(`"waiter"`), []byte(`"Waiter"`), 1)} {
		write(t, file, bad)
		call(t, status, invalid, "save", path, file)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{raw[:len(raw)-1], raw[:len(raw)/2], bytes.Replace(raw, []byte(n.Objective), []byte("changed"), 1), append(raw, '}')} {
		write(t, path, bad)
		call(t, status, invalid, "resume", path)
	}
}

func TestFreshnessBoundaries(t *testing.T) {
	e, n := fixture()
	n.Deadline = now.Add(48 * time.Hour)
	seconds := 10
	e.Observation.FreshForSeconds = &seconds
	for _, tc := range []struct {
		age  time.Duration
		want error
	}{{9 * time.Second, nil}, {10 * time.Second, stale}} {
		if _, err := fromStatus(bytes.NewReader(encode(e)), n, now.Add(tc.age)); err != tc.want {
			t.Fatal(err)
		}
	}
	e.Observation.FreshForSeconds = nil
	if _, err := fromStatus(bytes.NewReader(encode(e)), n, now.Add(24*time.Hour)); err != stale {
		t.Fatal(err)
	}
	e.State = model.StateCompleted
	if _, err := fromStatus(bytes.NewReader(encode(e)), n, now); err != invalid {
		t.Fatal(err)
	}
}

func TestLifecycle(t *testing.T) {
	path, file, e, n := setup(t)
	call(t, encode(e), nil, "save", path, file)
	cancelled := e
	cancelled.State, cancelled.TerminalAt, cancelled.Liveness = model.StateCancelled, &now, model.LivenessExited
	call(t, encode(cancelled), stopped, "resume", path)
	call(t, encode(cancelled), stopped, "save", path, file)
	if err := run([]string{"resume", path}, bytes.NewReader(encode(e)), io.Discard, func() time.Time { return n.Deadline }); err != stale {
		t.Fatal(err)
	}
	for _, edit := range []func(*model.Execution){
		func(x *model.Execution) { x.DeadlineAt = &now },
		func(x *model.Execution) { x.Observation.Integrity = model.IntegrityConflicted },
		func(x *model.Execution) { x.UpdatedAt = now.Add(time.Minute) },
		func(x *model.Execution) { zero := 0; x.Observation.FreshForSeconds = &zero },
		func(x *model.Execution) { x.SupersededBy = &e.ID },
		func(x *model.Execution) { x.Liveness = model.LivenessUnreachable },
	} {
		other := e
		edit(&other)
		call(t, encode(other), stale, "resume", path)
	}
	for state, want := range map[model.State]string{model.StateCompleted: "verify_delivery_do_not_repeat", model.StateFailed: "reconcile_with_authority", model.StateOrphaned: "reconcile_with_authority", model.StateAttention: "reconcile_with_authority"} {
		p, f, x, _ := setup(t)
		x.State, x.Liveness = state, model.LivenessBlocked
		if state.Terminal() {
			x.Liveness, x.TerminalAt = model.LivenessExited, &now
		}
		call(t, encode(x), nil, "save", p, f)
		if !strings.Contains(call(t, encode(x), nil, "resume", p), want) {
			t.Fatal(state)
		}
	}
}

func TestSubmissionIsNotRemoteCompletion(t *testing.T) {
	path, file, e, n := setup(t)
	e.Adapter = "claude-cloud"
	e.State, e.Liveness, e.TerminalAt = model.StateCompleted, model.LivenessExited, &now
	e.CloudReceipt = &model.CloudReceipt{Collection: model.CloudCollectionAsyncSession, SessionID: "session_private-canary"}
	n.DeliveryRef = "sha256:" + strings.Repeat("c", 64)
	n.ProofRefs = append(n.ProofRefs, n.DeliveryRef)
	write(t, file, encode(n))
	call(t, encode(e), nil, "save", path, file)
	out := call(t, encode(e), nil, "resume", path)
	if !strings.Contains(out, "verify_remote_work_do_not_repeat") || strings.Contains(out, "private-canary") {
		t.Fatal("incorrect submission receipt")
	}
	e.CloudReceipt.SessionID = "session_replacement"
	call(t, encode(e), stale, "resume", path)
	old, err := readPacket(path)
	if err != nil {
		t.Fatal(err)
	}
	e.Revision++
	call(t, encode(e), conflict, "save", path, file, old.Digest)
	e.CloudReceipt = nil
	call(t, encode(e), invalid, "resume", path)
	call(t, encode(e), invalid, "save", path, file, old.Digest)
}

func TestCloudCompletionRequiresEvidence(t *testing.T) {
	e, n := fixture()
	e.State, e.Liveness, e.TerminalAt = model.StateCompleted, model.LivenessExited, &now
	for _, tc := range []struct {
		adapter, id string
		submission  bool
		want        error
	}{
		{"codex-cloud", "", false, invalid},
		{"claude-cloud", "", false, invalid},
		{"codex-cloud", "bad-id", false, invalid},
		{"codex-cloud", "task_e_legacy", true, nil},
		{"claude-cloud", "session_legacy", true, nil},
		{"codex-cloud", "6b1b323c-e9dc-83ec-afaf-28589cd60159", false, nil},
	} {
		e.Adapter, e.CloudReceipt = tc.adapter, nil
		if tc.id != "" {
			e.CloudReceipt = &model.CloudReceipt{SessionID: tc.id}
		}
		p, err := fromStatus(bytes.NewReader(encode(e)), n, now)
		if err != tc.want || p.Body.Execution.SubmissionOnly != tc.submission {
			t.Fatalf("%s %q: submission=%v err=%v", tc.adapter, tc.id, p.Body.Execution.SubmissionOnly, err)
		}
	}
}

func TestMulticaUncertainAndBound(t *testing.T) {
	path, file, e, n := setup(t)
	e.Mode, e.Authority, e.Adapter = model.ModeMultica, model.AuthorityMultica, "multica"
	e.State, e.Liveness = model.StateStarting, model.LivenessUnknown
	e.LastOperationFailure = &model.OperationFailure{Stage: "issue_create", Category: "timeout", RecordedAt: now, RemoteCreationUncertain: true}
	call(t, encode(e), nil, "save", path, file)
	old, _ := readPacket(path)
	n.DeliveryRef = "sha256:" + strings.Repeat("b", 64)
	n.ProofRefs = append(n.ProofRefs, n.DeliveryRef)
	write(t, file, encode(n))
	call(t, encode(e), invalid, "save", path, file, old.Digest)
	e.Revision++
	e.State, e.TerminalAt, e.Liveness = model.StateCompleted, &now, model.LivenessExited
	for _, typ := range []ids.Type{ids.TypeIssue, ids.TypeRun} {
		e.SourceBindings = append(e.SourceBindings, model.SourceBinding{Kind: "multica_" + string(typ), AliasID: word(typ), Fingerprint: digest(string(typ))})
	}
	call(t, encode(e), nil, "save", path, file, old.Digest)
	out := call(t, encode(e), nil, "resume", path)
	for _, expected := range []string{"verify_acceptance", word(ids.TypeIssue).String(), word(ids.TypeRun).String()} {
		if !strings.Contains(out, expected) {
			t.Fatal(expected)
		}
	}
}

func TestPrivateFilesAndConcurrentWriter(t *testing.T) {
	path, file, e, _ := setup(t)
	dir := filepath.Dir(path)
	lock, err := privateDir(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	call(t, encode(e), unsafeFile, "save", path, file)
	lock.Close()
	if err := os.Symlink(file, path); err != nil {
		t.Fatal(err)
	}
	call(t, encode(e), unsafeFile, "save", path, file)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	call(t, encode(e), nil, "save", path, file)
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	call(t, encode(e), unsafeFile, "resume", path)
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	call(t, encode(e), unsafeFile, "save", path, file)
}

func TestPreparedDispatchKeepsOriginalFreshness(t *testing.T) {
	e, n := fixture()
	e.Mode, e.Authority, e.Adapter = model.ModeMultica, model.AuthorityMultica, "multica"
	e.State, e.Liveness = model.StateStarting, model.LivenessUnknown
	prepared := "dispatch_prepared"
	e.SourceState = &prepared
	e.Observation.Source = model.ObservationUnknown
	e.Observation.ObservedAt = e.CreatedAt.Add(-time.Millisecond)
	e.Capabilities.NegotiatedAt = e.Observation.ObservedAt
	e.LastOperationFailure = &model.OperationFailure{Stage: "issue_create", Category: "timeout", RecordedAt: now, RemoteCreationUncertain: true}
	check := func(want error) {
		t.Helper()
		if _, err := fromStatus(bytes.NewReader(encode(e)), n, now); !errors.Is(err, want) {
			t.Fatalf("got %v, want %v", err, want)
		}
	}
	check(nil)
	e.SourceState = nil
	check(stale)
	e.SourceState = &prepared
	e.Capabilities.NegotiatedAt = now
	check(stale)
	e.Capabilities.NegotiatedAt = e.Observation.ObservedAt
	seconds := 60
	e.Observation.FreshForSeconds = &seconds
	check(stale)
	e.Observation.FreshForSeconds = nil
	n.DeliveryRef = "sha256:" + strings.Repeat("b", 64)
	n.ProofRefs = append(n.ProofRefs, n.DeliveryRef)
	check(invalid)
}
