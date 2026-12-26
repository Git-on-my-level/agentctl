package runtime_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/adapter"
	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/runtime"
	"github.com/Git-on-my-level/agentctl/internal/store"
	"github.com/Git-on-my-level/agentctl/internal/supervisor"
	"github.com/Git-on-my-level/agentctl/internal/testutil"
)

// Keep the CLI wiring boundary honest as store evolves independently.
var _ runtime.Journal = (*store.Journal)(nil)

func TestEngineWritesStoreAcceptedSemanticEvents(t *testing.T) {
	root := testutil.TempDir(t)
	executable := filepath.Join(root, "fixture-agent")
	body := "#!/bin/sh\nset -eu\nprintf '%s\\n' '{\"type\":\"session.started\",\"session_id\":\"store-session\"}' '{\"type\":\"result\",\"result\":\"bounded summary\",\"is_error\":false}'\n"
	if err := os.WriteFile(executable, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	journal, err := store.Open(filepath.Join(root, "state", "journal.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = journal.Close() })
	engine, err := runtime.New(journal, runtime.Options{})
	if err != nil {
		t.Fatal(err)
	}
	execution, err := engine.Launch(context.Background(), runtime.LaunchOptions{
		Adapter: runtime.AdapterSpec{Name: "generic", Executable: executable},
		Request: adapter.LaunchRequest{Argv: []string{executable}, DiscoveryWindow: time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	if execution.State != model.StateCompleted {
		t.Fatalf("execution state = %s", execution.State)
	}
	events, err := journal.ListEvents(context.Background(), execution.ID, contracts.EventQuery{})
	if err != nil || len(events) != 1 || events[0].Kind != model.EventTerminal {
		t.Fatalf("events=%#v err=%v", events, err)
	}
}

var _ runtime.StatusContactWriter = (*store.Journal)(nil)

func TestEngineUpdateDoesNotMisclassifyContextCancellationAsConflict(t *testing.T) {
	root := testutil.TempDir(t)
	journal, err := store.Open(filepath.Join(root, "state", "journal.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = journal.Close() })
	roJournal, err := store.Open(filepath.Join(root, "state", "journal.db"), store.Options{ReadOnly: true})
	if err == nil {
		_ = roJournal.Close()
	}
	// Close rw handle and open read-only to prove non-conflict errors surface
	// immediately instead of retrying 3x into CodeConflict.
	now := time.Now().UTC()
	created, _, err := journal.CreateExecution(context.Background(), model.Execution{
		Authority: model.AuthorityNative, Adapter: "codex", Mode: model.ModeDirect, Acquisition: model.AcquisitionLaunched,
		State: model.StateRunning, Liveness: model.LivenessAlive, SourceBindings: []model.SourceBinding{},
		Capabilities: model.CapabilitySnapshot{NegotiatedAt: now, AdapterVersion: "0.1.0", Items: []model.CapabilityItem{}},
		Supersedes:   []ids.ExecutionID{},
		Observation:  model.Observation{Source: model.ObservationNativeStream, Integrity: model.IntegrityVerified, ObservedAt: now},
	}, contracts.MutationKey{})
	if err != nil {
		t.Fatal(err)
	}
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	ro, err := store.Open(filepath.Join(root, "state", "journal.db"), store.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ro.Close() })
	engine, err := runtime.New(ro, runtime.Options{})
	if err != nil {
		t.Fatal(err)
	}
	storeAdapter := runtime.SupervisorExecutions{Engine: engine}
	err = storeAdapter.ApplyProbe(context.Background(), created.ID.String(), supervisor.ProbeResult{
		State:      string(model.StateWaiting),
		ObservedAt: now.Add(time.Second),
	})
	var rtErr *runtime.Error
	if !errors.As(err, &rtErr) || rtErr.Code == runtime.CodeConflict || !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("read-only update error = %v (rtErr=%+v), want non-conflict wrapping ErrReadOnly", err, rtErr)
	}
}
