//go:build darwin || linux

package adapter

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"
)

func requireReliabilityError(t *testing.T, err error, code ErrorCode) {
	t.Helper()
	var problem *AdapterError
	if !errors.As(err, &problem) || problem.Code != code {
		t.Fatalf("error=%v want %s", err, code)
	}
}

// Exercise both finite launch protocols at the same barrier: the complete
// provider response has drained, but the local launcher has not exited.
// A Claude follow-up acknowledges submission only, even with ok=true.
func TestProviderReliabilityInterrupt(t *testing.T) {
	for _, route := range []struct {
		newAdapter     func() Adapter
		id, transcript string
		args           []string
	}{
		{NewCodexCloud, cloudThreadFixture, cloudJSONL(cloudStarted, cloudTurn, cloudAnswer, cloudCompleted), []string{"exec", "--cloud", "--json", "task"}},
		{NewClaudeCloud, claudeCloudSessionFixture, `{"ok":true,"session_id":"` + claudeCloudSessionFixture + `"}`, []string{"-p", "--cloud", claudeCloudSessionFixture, "--output-format", "json", "task"}},
	} {
		for _, stop := range []string{"cancel", "deadline"} {
			a := route.newAdapter()
			t.Run(a.Name()+"/"+stop, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				bin := writeNamedLauncher(t, "launcher", `printf '%s\n' '`+route.transcript+`'
exec 1>&-
exec /bin/sleep 30`)
				req := LaunchRequest{Argv: append([]string{bin}, route.args...), StartOnly: true, DiscoveryWindow: time.Millisecond, Env: []string{"HOME=" + t.TempDir(), "CLAUDE_CONFIG_DIR=" + t.TempDir()}}
				launch, err := a.Launch(ctx, req)
				if err != nil {
					t.Fatal(err)
				}
				ref := launch.Session.Ref
				kill := CancelRequest{Ref: ref, Signal: "kill"}
				defer a.Cancel(context.Background(), kill)
				rec := a.(interface {
					recordFor(SourceRef) *processRecord
				}).recordFor(ref)
				if rec == nil {
					t.Fatal("missing owned launcher")
				}
				for {
					rec.mu.Lock()
					pending := rec.cloudSubmission
					ready := pending != nil && pending.Success && pending.Data["session_id"] == route.id
					ended := rec.result != nil
					rec.mu.Unlock()
					if ended {
						t.Fatal("published before process exit")
					}
					if pending != nil {
						if !ready {
							t.Fatal("fixture did not produce a confirmed receipt")
						}
						break
					}
					if err := waitPoll(ctx, time.Millisecond); err != nil {
						t.Fatal(err)
					}
				}
				query := ResultRequest{Ref: ref}
				if got, err := a.Result(ctx, query); err != nil || got.State != StateRunning || got.Success || got.Content != "" {
					t.Fatalf("pending result=%+v err=%v", got, err)
				}
				if stop == "deadline" {
					// Expire the waiting deadline only once stdout is known to have drained.
					expired, release := context.WithDeadline(ctx, time.Unix(1, 0))
					defer release()
					_, err := a.Wait(expired, ref)
					requireReliabilityError(t, err, ErrTimeout)
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("lost deadline cause: %v", err)
					}
				} else if err := a.Cancel(ctx, kill); err != nil {
					t.Fatal(err)
				}
				got, err := a.Result(ctx, query)
				if err != nil || got.State != StateCancelled || got.Success || got.Content != "" || got.Summary != "" || got.ContentType != "" || got.ContentTruncated || got.Data["result_content_source"] != nil || got.Data["session_id"] != route.id || got.SessionRef.OpaqueID != route.id {
					t.Fatalf("interrupted result=%+v err=%v", got, err)
				}
				if err := a.Cancel(ctx, kill); err != nil {
					t.Fatal(err)
				}
				if replay, err := a.Wait(ctx, ref); err != nil || !reflect.DeepEqual(replay, got) {
					t.Fatalf("duplicate cancellation changed result=%+v err=%v", replay, err)
				}
				// A new adapter has no local process custody. The retained ID cannot
				// prove the remote work was stopped, or even supply a native result.
				fresh := route.newAdapter()
				_, err = fresh.Wait(ctx, got.SessionRef)
				requireReliabilityError(t, err, ErrNotFound)
				_, err = fresh.Result(ctx, ResultRequest{Ref: got.SessionRef})
				requireReliabilityError(t, err, ErrCapabilityUnavailable)
				requireReliabilityError(t, fresh.Cancel(ctx, CancelRequest{Ref: got.SessionRef}), ErrCapabilityUnavailable)
			})
		}
	}
}

func TestProviderReliabilityRetry(t *testing.T) {
	// A duplicated start and an abandoned answer precede the retry. Only the
	// final terminal event and its own answer can authorize successful delivery.
	const retry = `{"type":"error","message":"reconnecting"}`
	const failed = `{"type":"turn.failed","error":"connection lost"}`
	for _, tc := range []struct{ name, end, answer, diagnostic string }{
		{"duplicate_completion", cloudJSONL(cloudCompleted, cloudCompleted), "verified", ""},
		{"late_failure", cloudJSONL(cloudCompleted, failed), "", "cloud_turn_failed"},
		{"retry_without_answer", cloudJSONL(cloudTurn, cloudCompleted), "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := cloudJSONL(cloudStarted, cloudTurn, cloudAnswer, retry, cloudStarted, cloudTurn, cloudAgentMessage("verified"), tc.end)
			bin := writeCloudLauncher(t, t.TempDir(), stream, "0")
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			launch, err := NewCodexCloud().Launch(ctx, LaunchRequest{Argv: []string{bin, "exec", "--cloud", "--json", "task"}})
			r := launch.Result
			if err != nil || r == nil {
				t.Fatalf("launch=%+v err=%v", launch, err)
			}
			diagnostic, _ := r.Data["diagnostic_code"].(string)
			wantState := StateCompleted
			if tc.diagnostic != "" {
				wantState = StateFailed
			}
			if r.State != wantState || r.Success != (tc.diagnostic == "") || diagnostic != tc.diagnostic || r.Data["session_id"] != cloudThreadFixture || r.Content != tc.answer || strings.Contains(r.Content+r.Error+r.Summary, "PRIVATE ANSWER") {
				t.Fatalf("result=%+v", r)
			}
		})
	}
}

func TestLimitedWriterExactFitAndOverflow(t *testing.T) {
	var buf bytes.Buffer
	w := &limitedWriter{w: &buf, n: 5}
	n, err := w.Write([]byte("hello"))
	if n != 5 || err != nil || buf.String() != "hello" {
		t.Fatalf("exact fit: n=%d err=%v buf=%q", n, err, buf.String())
	}
	if n, err := w.Write(nil); n != 0 || err != nil {
		t.Fatalf("zero write at limit: n=%d err=%v", n, err)
	}
	if n, err := w.Write([]byte("!")); n != 0 || err != io.ErrShortWrite {
		t.Fatalf("overflow at zero: n=%d err=%v", n, err)
	}

	buf.Reset()
	w = &limitedWriter{w: &buf, n: 3}
	if n, err := w.Write([]byte("abcdef")); n != 3 || err != io.ErrShortWrite || buf.String() != "abc" {
		t.Fatalf("partial overflow: n=%d err=%v buf=%q", n, err, buf.String())
	}
}

func TestRecordForConcurrentOpaqueIDUpdate(t *testing.T) {
	a := newNativeAdapter(nativeConfig{Manifest: Manifest{Adapter: "codex"}})
	rec := &processRecord{ref: SourceRef{Adapter: "codex", Kind: "codex_session", OpaqueID: "init"}}
	a.mu.Lock()
	a.byPID[12345] = rec
	a.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 500 {
			rec.mu.Lock()
			rec.ref.OpaqueID = "discovered"
			rec.mu.Unlock()
			rec.mu.Lock()
			rec.ref.OpaqueID = "init"
			rec.mu.Unlock()
		}
	}()
	for range 500 {
		_ = a.recordFor(SourceRef{Adapter: "codex", OpaqueID: "discovered"})
	}
	<-done
}

func TestArgvHasFlagShortSlices(t *testing.T) {
	if argvHasFlag(nil, "--cloud") || argvHasFlag([]string{"claude"}, "--cloud") {
		t.Fatal("short argv must not match or panic")
	}
}
