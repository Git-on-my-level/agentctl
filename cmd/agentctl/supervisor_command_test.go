package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/callback"
	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	agentruntime "github.com/Git-on-my-level/agentctl/internal/runtime"
	"github.com/Git-on-my-level/agentctl/internal/store"
	"github.com/Git-on-my-level/agentctl/internal/subscription"
	"github.com/Git-on-my-level/agentctl/internal/supervisor"
	"github.com/Git-on-my-level/agentctl/internal/testutil"
	"github.com/Git-on-my-level/agentctl/internal/unixsocket"
)

func TestUnixSocketLengthHasTypedUsageError(t *testing.T) {
	state := filepath.Join(testutil.TempDir(t), "absent")
	path := "/" + strings.Repeat("x", unixsocket.PathLimit)
	for _, args := range [][]string{
		{"supervisor", "status", "--socket", path},
		{"supervisor", "run", "--state-dir", state, "--socket", path},
		{"--journal", filepath.Join(state, "journal.db"), "subscribe", "create", "--authority", "native", "--destination", "unix", "--target", path},
	} {
		var stdout, stderr bytes.Buffer
		a := testApp(&stdout, &stderr)
		if code := a.run(context.Background(), args); code != 2 {
			t.Fatalf("exit=%d output=%s", code, stdout.String())
		}
		var doc struct {
			Error struct {
				Code      string `json:"code"`
				Retryable bool   `json:"retryable"`
				Details   struct {
					Reason    string `json:"reason"`
					MaxBytes  int    `json:"max_bytes"`
					PathBytes int    `json:"path_bytes"`
				} `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
			t.Fatalf("single error envelope: %v output=%s", err, stdout.String())
		}
		if doc.Error.Code != "usage" || doc.Error.Retryable || doc.Error.Details.Reason != "unix_socket_path_too_long" || doc.Error.Details.MaxBytes != unixsocket.PathLimit || doc.Error.Details.PathBytes != len(path) {
			t.Fatalf("length diagnostic: %s", stdout.String())
		}
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("invalid socket path mutated state: %v", err)
	}
}

func TestDefaultSupervisorSocketFollowsStateContract(t *testing.T) {
	root := testutil.TempDir(t)
	a := &app{getenv: func(key string) string {
		switch key {
		case "AGENTCTL_STATE_HOME":
			return filepath.Join(root, "explicit")
		case "XDG_STATE_HOME":
			return filepath.Join(root, "xdg")
		default:
			return ""
		}
	}}
	got, problem := a.defaultSupervisorSocket()
	if problem != nil {
		t.Fatal(problem)
	}
	want := filepath.Join(root, "explicit", "supervisor.sock")
	if got != want {
		t.Fatalf("socket=%q want %q", got, want)
	}
	a.getenv = func(key string) string {
		if key == "XDG_STATE_HOME" {
			return filepath.Join(root, "xdg")
		}
		return ""
	}
	got, problem = a.defaultSupervisorSocket()
	if problem != nil {
		t.Fatal(problem)
	}
	want = filepath.Join(root, "xdg", "agentctl", "supervisor.sock")
	if got != want {
		t.Fatalf("socket=%q want %q", got, want)
	}
}

func TestLinuxSupervisorPlanUsesXDGConfigHome(t *testing.T) {
	root := testutil.TempDir(t)
	xdg := filepath.Join(root, "xdg-config")
	t.Setenv("HOME", filepath.Join(root, "home"))
	stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	a := testApp(stdout, stderr)
	a.getenv = func(key string) string {
		if key == "XDG_CONFIG_HOME" {
			return xdg
		}
		return ""
	}
	executable := filepath.Join(root, "agentctl")
	state := filepath.Join(root, "state")
	if code := a.run(context.Background(), []string{"--output", "json", "supervisor", "plan", "--platform", "linux", "--executable", executable, "--state-dir", state}); code != 0 {
		t.Fatalf("plan exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	var doc struct {
		Result struct {
			Path string `json:"Path"`
		} `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(xdg, "systemd", "user", "io.agentctl.supervisor.service")
	if doc.Result.Path != want {
		t.Fatalf("path=%q want=%q", doc.Result.Path, want)
	}

	stdout.Reset()
	stderr.Reset()
	a.getenv = func(key string) string {
		if key == "XDG_CONFIG_HOME" {
			return "relative"
		}
		return ""
	}
	if code := a.run(context.Background(), []string{"--output", "json", "supervisor", "plan", "--platform", "linux", "--executable", executable, "--state-dir", state}); code != 2 {
		t.Fatalf("relative XDG_CONFIG_HOME exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
}

func TestLongRunningSupervisorReleasesJournalBetweenCycles(t *testing.T) {
	root := testutil.TempDir(t)
	journalPath := filepath.Join(root, "state", "journal.db")
	stateDir := filepath.Join(root, "d")
	socketPath := filepath.Join(testutil.SocketDir(t), "s")

	// Seed one durable execution so subscribe create is a real journal
	// mutation, not merely a competing open.
	seedOut, seedErr := &bytes.Buffer{}, &bytes.Buffer{}
	seed := testApp(seedOut, seedErr)
	if code := seed.run(context.Background(), []string{"--output", "json", "--journal", journalPath, "run", "--adapter", "generic-process", "--", "/bin/echo", `{"type":"result","status":"completed"}`}); code != 0 {
		t.Fatalf("seed run exit=%d stdout=%s stderr=%s", code, seedOut.String(), seedErr.String())
	}
	var seedDoc struct {
		Result model.Execution `json:"result"`
	}
	if err := json.Unmarshal(seedOut.Bytes(), &seedDoc); err != nil {
		t.Fatal(err)
	}
	if seedDoc.Result.ID.IsZero() {
		t.Fatal("seed execution ID is empty")
	}

	serviceOut, serviceErr := &bytes.Buffer{}, &bytes.Buffer{}
	serviceApp := testApp(serviceOut, serviceErr)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serviceDone := make(chan int, 1)
	go func() {
		serviceDone <- serviceApp.run(ctx, []string{"--output", "json", "--journal", journalPath, "supervisor", "run", "--interval", "20ms", "--state-dir", stateDir, "--socket", socketPath})
	}()

	deadline := time.Now().Add(3 * time.Second)
	for {
		if response, err := supervisor.Request(context.Background(), socketPath, "status"); err == nil && response.OK && response.Status != nil && response.Status.Running {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-serviceDone
			t.Fatalf("supervisor did not become ready; stdout=%s stderr=%s", serviceOut.String(), serviceErr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}

	mutationOut, mutationErr := &bytes.Buffer{}, &bytes.Buffer{}
	mutationApp := testApp(mutationOut, mutationErr)
	mutationDone := make(chan int, 1)
	go func() {
		mutationDone <- mutationApp.run(context.Background(), []string{"--output", "json", "--journal", journalPath, "subscribe", "create", "--execution", seedDoc.Result.ID.String(), "--kind", "terminal", "--destination", "file", "--target", filepath.Join(root, "callbacks", "callback.ndjson")})
	}()
	select {
	case code := <-mutationDone:
		if code != 0 {
			t.Fatalf("concurrent journal mutation exit=%d stdout=%s stderr=%s", code, mutationOut.String(), mutationErr.String())
		}
	case <-time.After(2 * time.Second):
		cancel()
		<-serviceDone
		t.Fatalf("concurrent journal mutation remained blocked; supervisor likely retained bbolt lock; stderr=%s", mutationErr.String())
	}

	cancel()
	select {
	case code := <-serviceDone:
		if code != 0 {
			t.Fatalf("supervisor exit=%d stdout=%s stderr=%s", code, serviceOut.String(), serviceErr.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("supervisor did not shut down")
	}
}

func TestSupervisorJournalOperationsHonorCancellationWhileLocked(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "state", "journal.db")
	journal, err := store.Open(path, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	outbox := journalSupervisorOutbox{path: path}
	for _, operation := range []func() error{
		func() error { _, err := outbox.ListPending(ctx); return err },
		func() error { return outbox.MarkAcknowledged(ctx, "unused") },
		func() error { return outbox.ScheduleRetry(ctx, "unused", time.Now(), "test") },
		func() error { return outbox.MarkDeadLetter(ctx, "unused", "test") },
		func() error { _, err := outbox.BeginAttempt(ctx, "unused"); return err },
		func() error { return (callbackTransport{journalPath: path}).Deliver(ctx, agentruntime.OutboxRecord{}) },
	} {
		done := make(chan error, 1)
		go func() { done <- operation() }()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v; want cancellation", err)
			}
		case <-time.After(time.Second):
			t.Fatal("cancelled operation waited for journal lock")
		}
	}
}

func TestScopedJournalRecordsStatusContact(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "state", "journal.db")
	journal, err := store.Open(path, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	created, _, err := journal.CreateExecution(context.Background(), model.Execution{
		Authority: model.AuthorityNative, Adapter: "codex", Mode: model.ModeDirect, Acquisition: model.AcquisitionLaunched,
		State: model.StateRunning, Liveness: model.LivenessAlive, SourceBindings: []model.SourceBinding{},
		Capabilities: model.CapabilitySnapshot{NegotiatedAt: now, AdapterVersion: "0.1.0", Items: []model.CapabilityItem{}},
		Supersedes:   []ids.ExecutionID{},
		Observation:  model.Observation{Source: model.ObservationStatusAPI, Integrity: model.IntegrityVerified, ObservedAt: now},
	}, contracts.MutationKey{})
	if err != nil {
		t.Fatal(err)
	}
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	contactAt := now.Add(30 * time.Second)
	if err := (scopedJournal{path: path}).RecordStatusContact(context.Background(), created.ID, contactAt); err != nil {
		t.Fatal(err)
	}
	ro, err := store.Open(path, store.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	idx, err := ro.StatusContactIndex(context.Background())
	if err != nil || !idx[created.ID].Equal(contactAt) {
		t.Fatalf("StatusContactIndex = %v err=%v, want %v", idx, err, contactAt)
	}
}

func TestCallbackTransportWebhookClassifies4xxAndRedirectAsPermanent(t *testing.T) {
	t.Setenv("AGENTCTL_TEST_WEBHOOK_KEY", "test-signing-key-0123456789")
	for _, tc := range []struct {
		name      string
		handler   http.HandlerFunc
		permanent bool
	}{
		{"404 permanent", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }, true},
		{"401 not dead-lettered", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }, false},
		{"403 not dead-lettered", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }, false},
		{"302 redirect permanent", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://127.0.0.1/elsewhere", http.StatusFound)
		}, true},
		{"503 retryable", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }, false},
		{"200 bad ack retryable", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()
			dir := testutil.TempDir(t)
			path := filepath.Join(dir, "state", "journal.db")
			j, err := store.Open(path, store.Options{})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			sub := subscription.Subscription{
				State:     subscription.StateActive,
				Filter:    subscription.EventFilter{Authority: "native"},
				ExpiresAt: now.Add(time.Hour),
				Destination: callback.Destination{
					Kind:          callback.DestinationWebhook,
					Path:          srv.URL,
					AllowedHosts:  []string{"127.0.0.1"},
					CredentialRef: "env:AGENTCTL_TEST_WEBHOOK_KEY",
				},
			}
			stored, _, err := j.PutSubscription(context.Background(), sub)
			if err != nil {
				t.Fatal(err)
			}
			if err := j.Close(); err != nil {
				t.Fatal(err)
			}
			env := callback.Envelope{
				SchemaVersion:  1,
				DeliveryID:     "dlv_01j2a3b4c5d6e7f8g9h0j1k2m3",
				SubscriptionID: stored.ID,
				EventID:        "evt_01j2a3b4c5d6e7f8g9h0j1k2m3",
				EventDedupeKey: "sha256:" + strings.Repeat("a", 64),
				Attempt:        1,
				Nonce:          "nonce-1234567890",
				SentAt:         now,
				ExpiresAt:      now.Add(5 * time.Minute),
				Event:          json.RawMessage(`{"kind":"terminal"}`),
			}
			payload, err := env.CanonicalBody()
			if err != nil {
				t.Fatal(err)
			}
			err = (callbackTransport{journalPath: path, stateDir: filepath.Join(dir, "state")}).Deliver(context.Background(), agentruntime.OutboxRecord{
				ID:             env.DeliveryID,
				SubscriptionID: stored.ID,
				Attempts:       1,
				Payload:        payload,
			})
			var pe *supervisor.PermanentDeliveryError
			var re *supervisor.RetryableDeliveryError
			if strings.HasPrefix(tc.name, "401") || strings.HasPrefix(tc.name, "403") {
				var paused *supervisor.PausedDeliveryError
				if !errors.As(err, &paused) {
					t.Fatalf("wanted paused delivery, got %T", err)
				}
			} else if tc.permanent {
				if !errors.As(err, &pe) {
					t.Fatalf("got %T (%v), want *supervisor.PermanentDeliveryError", err, err)
				}
			} else if !errors.As(err, &re) {
				t.Fatalf("got %T (%v), want *supervisor.RetryableDeliveryError", err, err)
			}
		})
	}
}

func TestResolveCredentialBoundsSizeAndRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "cred.key")
	if err := os.WriteFile(good, []byte("secret-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := resolveCredential("file:" + good)
	if err != nil || string(got) != "secret-token" {
		t.Fatalf("resolveCredential(good) = %q err=%v", got, err)
	}

	link := filepath.Join(dir, "cred-link.key")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveCredential("file:" + link); err == nil {
		t.Fatal("resolveCredential followed symlink")
	}

	oversized := filepath.Join(dir, "big.key")
	if err := os.WriteFile(oversized, bytes.Repeat([]byte("a"), maxCredentialFileBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveCredential("file:" + oversized); err == nil {
		t.Fatal("resolveCredential accepted oversized credential file")
	}
}
