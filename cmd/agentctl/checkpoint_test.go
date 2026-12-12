//go:build darwin || linux

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/testutil"
)

// Exercise the CLI's actual redacted status renderer, including its clock
// semantics. All external operations are supplied by local fake launchers.
func TestCheckpointStatusExports(t *testing.T) {
	dir := testutil.TempDir(t)
	bin := filepath.Join(dir, "checkpoint")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../../tools/checkpoint").CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
	save := func(t *testing.T, raw string, e model.Execution, wantError string) {
		t.Helper()
		dir := testutil.TempDir(t)
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		path, file := filepath.Join(dir, "packet"), filepath.Join(dir, "notes")
		notes, err := json.Marshal(map[string]any{
			"execution_ref": "agentctl://" + e.OriginHostID.String() + "/" + e.ID.String(),
			"objective":     "Reconcile dispatch", "decisions": []string{}, "proof_refs": []string{},
			"open_work": []string{"Check existing execution"}, "waiter": "manual", "deadline_at": time.Now().Add(time.Hour),
			"remaining_actions": []string{"Confirm delivery"}, "restrictions": []string{"Do not repeat"}, "delivery_ref": "unknown",
		})
		if err != nil || os.WriteFile(file, notes, 0600) != nil {
			t.Fatal("write notes")
		}
		cmd := exec.CommandContext(t.Context(), bin, "save", path, file)
		cmd.Stdin = strings.NewReader(raw)
		out, err := cmd.CombinedOutput()
		if wantError != "" {
			if err == nil || !strings.Contains(string(out), wantError) {
				t.Fatalf("expected %q on save, got %v: %s", wantError, err, out)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("refused status left a packet")
			}
			return
		}
		if err != nil {
			t.Fatalf("save: %v: %s", err, out)
		}
		cmd = exec.CommandContext(t.Context(), bin, "resume", path)
		cmd.Stdin = strings.NewReader(raw)
		if out, err := cmd.CombinedOutput(); err != nil || !bytes.Contains(out, []byte("verify_delivery_do_not_repeat")) {
			t.Fatalf("resume: %v: %s", err, out)
		}
	}
	t.Run("uncertain dispatch", func(t *testing.T) {
		root := testutil.TempDir(t)
		fake, _ := writeDispatchFixture(t, root,
			`[{"id":"agent-sol","name":"M5 Codex","model":"gpt-5.6-sol","runtime_id":"runtime-m5","status":"idle"}]`,
			`[{"id":"runtime-m5","custom_name":"M5 MBP","provider":"codex","status":"online"}]`)
		config, journal := filepath.Join(root, "config.json"), filepath.Join(root, "state", "journal.db")
		writeDispatchConfig(t, config, fake, []any{map[string]any{"agent": "codex", "model": "gpt-5.6-sol", "speed": "regular", "use_for": "alias:sol"}}, map[string]any{"m5": "m5-mbp"})
		t.Setenv("AGENTCTL_TEST_CREATE_JSON", "{}")
		var stdout, stderr bytes.Buffer
		a := testApp(&stdout, &stderr)
		a.stdinIsTerminal = func() bool { return false }
		a.stdin = strings.NewReader("private task")
		flags := []string{"--journal", journal, "--config", config, "--output", "json"}
		if code := a.run(t.Context(), append(flags, "dispatch", "--route", "m5 sol", "--title", "Review", "--prompt-stdin", "--idempotency-key", "checkpoint-test")); code != output.ExitCodeFor(output.CodeRemoteFailure) {
			t.Fatalf("dispatch exit %d", code)
		}
		items, err := (scopedJournal{path: journal}).ListExecutions(t.Context(), false)
		if err != nil || len(items) != 1 {
			t.Fatalf("dispatch not recorded: %v", err)
		}
		e := items[0]
		if e.LastOperationFailure == nil || !e.LastOperationFailure.RemoteCreationUncertain || !e.Observation.ObservedAt.Before(e.CreatedAt) {
			t.Fatal("fixture did not exercise uncertain pre-insertion observation")
		}
		stdout.Reset()
		if code := a.run(t.Context(), append(flags, "status", e.ID.String())); code != 0 {
			t.Fatalf("status exit %d", code)
		}
		save(t, stdout.String(), e, "")
	})
	t.Run("forwarded read is not an authority revision", func(t *testing.T) {
		f := newRemoteFixture(t)
		code, out := f.invoke("private task")
		if code != 0 {
			t.Fatalf("launch exit %d", code)
		}
		id := remoteLocalID(t, out)
		f.writeJSON(t, "terminal", map[string]any{"id": remoteTestID, "origin_host_id": remoteTestHost, "state": "running", "liveness": "alive"})
		var current, previous struct{ Result model.Execution }
		for range 2 {
			code, raw := f.command("", "--output", "json", "status", id)
			if code != 0 || json.Unmarshal([]byte(raw), &current) != nil || !current.Result.RemoteForwarded() {
				t.Fatalf("missing forwarded status, exit %d", code)
			}
			if previous.Result.Revision != 0 && (current.Result.Revision != previous.Result.Revision || !current.Result.Observation.ObservedAt.After(previous.Result.Observation.ObservedAt)) {
				t.Fatal("expected a fresh local timestamp on the same forwarding revision")
			}
			previous = current
			save(t, raw, current.Result, "export status on the execution host")
		}
	})
}
