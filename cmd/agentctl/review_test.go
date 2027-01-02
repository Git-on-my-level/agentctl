package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.etcd.io/bbolt"

	"github.com/Git-on-my-level/agentctl/internal/adapter"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/store"
)

func TestOpenCodeReview(t *testing.T) {
	for _, tc := range []struct {
		name, label, action string
		attempts            int
		success             bool
	}{
		{"recover", "patch-review", "recover", 2, true},
		{"signal", "review", "signal", 2, false},
		{"bounded", "review", "fail", 2, false},
		{"ordinary", "implementation", "fail", 1, false},
		{"cancelled", "review", "cancel", 1, false},
		{"known", "review", "known", 1, false},
		{"logged-permission", "review", "permission", 1, false},
		{"logged-auth", "review", "auth", 1, false},
		{"logged-policy", "review", "policy", 1, false},
		{"logged-network", "review", "network", 1, false},
		{"deadline", "review", "sleep", 1, false},
		{"retry-deadline", "review", "retry-sleep", 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOpenCodeDelegateFixture(t)
			t.Setenv("MULTICA_TASK_ID", "")
			action := tc.action
			if tc.label == "implementation" {
				action = "ordinary"
			}
			t.Setenv("TEST_REVIEW_ACTION", action)
			t.Setenv("TEST_REVIEW_COUNT", f.count)
			config, err := os.ReadFile(f.config)
			if err != nil {
				t.Fatal(err)
			}
			config = bytes.ReplaceAll(config, []byte("zai/glm-5.3"), []byte("morph/morph-dsv41flash-1214"))
			if err := os.WriteFile(f.config, config, 0600); err != nil {
				t.Fatal(err)
			}
			const request = `{"schema_version":1,"request_key":"review-test","selector":{"model":"morph/morph-dsv41flash-1214"}}`
			if err := os.WriteFile(f.request, []byte(request), 0600); err != nil {
				t.Fatal(err)
			}
			script := `#!/bin/sh
if [ "$1" = "--version" ]; then echo 'opencode 2.3.2'; exit 0; fi
case " $* " in *" --model morph/morph-dsv41flash-1214 "*) ;; *) exit 21;; esac
for arg do prompt="$arg"; done
[ "$prompt" = "fixture-prompt" ] || exit 22
case " $* " in
 *" --print-logs --log-level debug "*) [ "$TEST_REVIEW_ACTION" != ordinary ] || exit 23 ;;
 *) [ "$TEST_REVIEW_ACTION" = ordinary ] || exit 24 ;;
esac
echo launch >> "$TEST_REVIEW_COUNT"
echo 'DEBUG 2027-01-01T00:00:00Z +12ms service=session.processor retrying prompt=fixture-prompt token=fixture-private' >&2
echo 'WARN service=provider error=connection reset by peer token=fixture-private' >&2
echo 'DEBUG service=provider authentication required' >&2
echo 'ERROR service=provider body=permission denied fixture-private' >&2
if [ "$TEST_REVIEW_ACTION" = permission ]; then echo 'ERROR service=provider error=permission denied token=fixture-private' >&2; exit 1; fi
if [ "$TEST_REVIEW_ACTION" = auth ]; then echo 'FATAL service=provider error=authentication required body=fixture-private' >&2; exit 1; fi
if [ "$TEST_REVIEW_ACTION" = policy ]; then echo 'ERROR service=provider error=refused by host policy' >&2; exit 1; fi
if [ "$TEST_REVIEW_ACTION" = network ]; then echo 'ERROR service=provider error=connection refused' >&2; exit 1; fi
if [ "$TEST_REVIEW_ACTION" = sleep ]; then sleep 30; fi
if [ "$TEST_REVIEW_ACTION" = retry-sleep ] && [ "$(wc -l < "$TEST_REVIEW_COUNT")" -gt 1 ]; then sleep 30; fi
if [ "$TEST_REVIEW_ACTION" = cancel ]; then exit 130; fi
if [ "$TEST_REVIEW_ACTION" = known ]; then echo 'permission denied' >&2; exit 1; fi
if [ "$TEST_REVIEW_ACTION" = recover ] && [ "$(wc -l < "$TEST_REVIEW_COUNT")" -gt 1 ]; then
  echo '{"type":"text","sessionID":"ses_second","part":{"type":"text","text":"fixture-answer","time":{"end":1}}}'
  echo '{"type":"step_finish","sessionID":"ses_second","part":{"type":"step-finish","reason":"stop","tokens":{"input":10}}}'
  exit 0
fi
echo '{"type":"step_finish","sessionID":"ses_first","part":{"type":"step-finish","reason":"stop","tokens":{"input":5}}}'
if [ "$TEST_REVIEW_ACTION" = signal ]; then kill -KILL $$; fi
echo 'fixture-private timeout' >&2
exit 1
`
			if err := os.WriteFile(filepath.Join(f.root, "opencode"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			args := []string{"--label", tc.label}
			if tc.action == "sleep" {
				args = append(args, "--timeout", "500ms")
			} else if tc.action == "retry-sleep" {
				args = append(args, "--timeout", "1s")
			}
			if tc.label != "implementation" {
				code, out := f.invoke("fixture-prompt", append(args, "--plan")...)
				expected := "15m0s"
				if tc.action == "sleep" {
					expected = "500ms"
				} else if tc.action == "retry-sleep" {
					expected = "1s"
				}
				if code != 0 || !strings.Contains(out, expected) {
					t.Fatalf("plan exit %d, expected %s", code, expected)
				}
				if _, err := os.Stat(f.journal); !os.IsNotExist(err) {
					t.Fatal("plan created journal")
				}
			}
			code, out := f.invoke("fixture-prompt", append(args, "--wait")...)
			if (code == 0) != tc.success {
				t.Fatalf("unexpected exit %d", code)
			}
			if tc.action != "sleep" && tc.action != "retry-sleep" {
				replay, _ := f.invoke("fixture-prompt", append(args, "--wait")...)
				if replay != code {
					t.Fatal("replay changed exit")
				}
			}
			launches, err := os.ReadFile(f.count)
			if err != nil || bytes.Count(launches, []byte("launch")) != tc.attempts {
				t.Fatalf("unexpected launches %d, err %v", len(launches), err)
			}
			j, err := store.Open(f.journal, store.Options{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			defer j.Close()
			rows, err := j.ListExecutions(context.Background(), false)
			if err != nil || len(rows) != tc.attempts {
				t.Fatalf("unexpected execution count %d", len(rows))
			}
			var total int64
			for _, row := range rows {
				if row.TokenUsage != nil {
					total += row.TokenUsage.Input
				}
				if tc.label == "implementation" {
					if row.ReviewLog != "" {
						t.Fatal("ordinary run logged")
					}
					continue
				}
				info, err := os.Stat(row.ReviewLog)
				if err != nil || info.Mode().Perm() != 0600 {
					t.Fatal("missing or insecure review log")
				}
				log, err := os.ReadFile(row.ReviewLog)
				if err != nil || bytes.Contains(log, []byte("fixture-private")) || bytes.Contains(log, []byte("fixture-prompt")) || !bytes.Contains(log, []byte("exit_code")) {
					t.Fatal("invalid diagnostics")
				}
				if !bytes.Contains(log, []byte(`"action":"retrying"`)) || !bytes.Contains(log, []byte(`"service":"session.processor"`)) || !bytes.Contains(log, []byte("connection reset by peer")) || bytes.Contains(log, []byte("fixture-answer")) {
					t.Fatal("missing debug or error evidence, or leaked answer")
				}
				if row.OpenCodeRecovery != nil && row.OpenCodeRecovery.Diagnostic != "" {
					t.Fatal("launched retry reported launch failure")
				}
				wantClass := map[string]string{
					"permission": "permission_denied", "auth": "authentication_required",
					"policy": "policy_refused", "network": "network",
				}[tc.action]
				if wantClass != "" && (!bytes.Contains(log, []byte(`"stderr_class":"`+wantClass+`"`)) || !strings.Contains(out, wantClass)) {
					t.Fatalf("missing terminal diagnostic %s", wantClass)
				}
				if strings.Contains(out, "fixture-private") || strings.Contains(out, "fixture-prompt") {
					t.Fatal("leaked diagnostic payload")
				}
				if tc.action == "signal" && !bytes.Contains(log, []byte(`"signal":`)) {
					t.Fatal("missing signal")
				}
				if row.RetryOf == nil && (tc.action == "fail" || tc.action == "recover") && !bytes.Contains(log, []byte(`"timeout_hint":true`)) {
					t.Fatal("missing timeout hint")
				}
				if tc.action == "retry-sleep" && row.RetryOf == nil {
					problem := decodeDelegateDiagnostic(t, out)
					if problem.Code != output.CodeTimeout || problem.Details["execution_id"] != row.ID.String() {
						t.Fatalf("retry deadline returned %s", out)
					}
				}
				if tc.action == "retry-sleep" && row.RetryOf != nil {
					chain := openCodeChain(t, out)
					if len(chain) != 2 || chain[0] != *row.RetryOf || chain[1] != row.ID {
						t.Fatalf("wrong retry chain %v", chain)
					}
				}
				if row.SupersededBy == nil && !strings.Contains(out, row.ReviewLog) {
					t.Fatal("missing log reference")
				}
			}
			if tc.success {
				if !strings.Contains(out, `"deadline_at":`) {
					t.Fatal("review receipt omitted deadline")
				}
				assertResultMatchesSchemaShape(t, out, "delegate-result.schema.json")
				chain := openCodeChain(t, out)
				if len(chain) != 2 {
					t.Fatal("expected two physical attempts")
				}
				var stdout, stderr bytes.Buffer
				app := testApp(&stdout, &stderr)
				j.Close()
				// Simulate a same-epoch writer that round-trips only the
				// execution fields it knows when updating the original turn.
				db, err := bbolt.Open(f.journal, 0600, nil)
				if err != nil {
					t.Fatal(err)
				}
				err = db.Update(func(tx *bbolt.Tx) error {
					bucket := tx.Bucket([]byte("executions"))
					key := []byte(chain[0].String())
					var legacy model.Execution
					if err := json.Unmarshal(bucket.Get(key), &legacy); err != nil {
						return err
					}
					legacy.Revision++
					raw, err := json.Marshal(legacy)
					if err != nil {
						return err
					}
					return bucket.Put(key, raw)
				})
				db.Close()
				if err != nil {
					t.Fatal(err)
				}
				code := app.run(context.Background(), []string{"--config", f.config, "--journal", f.journal, "status", chain[0].String()})
				if code != 0 || !strings.Contains(stdout.String(), `"review_log"`) || !strings.Contains(stdout.String(), `"state":"completed"`) {
					t.Fatal("status omitted review diagnostics")
				}
				code, out := f.invoke("fixture-prompt", append(args, "--wait", "--content")...)
				if code != 0 || strings.TrimSpace(out) != "fixture-answer" {
					t.Fatalf("logical result after legacy rewrite: %d %s", code, out)
				}
			}
			if tc.success && total != 15 {
				t.Fatalf("input tokens %d", total)
			}
		})
	}
}

func TestOpenCodeReviewStreamingLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "review.jsonl")
	var launch adapter.LaunchRequest
	if err := startReviewLog(context.Background(), model.Execution{ID: remoteTestID, ReviewLog: path}, &launch); err != nil {
		t.Fatal(err)
	}
	defer launch.ReviewExit(adapter.ReviewDiagnostics{})
	launch.ReviewEvent("opencode.error", "socket hang up token=fixture-private")
	launch.ReviewEvent("stderr", "ERROR service=provider error=stream closed body=fixture-private connection lost")
	launch.ReviewEvent("stderr", "ERROR env=fixture-private timeout")
	data, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(data, []byte("socket hang up")) || !bytes.Contains(data, []byte("stream closed")) || bytes.Contains(data, []byte("fixture-private")) || bytes.Contains(data, []byte("connection lost")) || bytes.Contains(data, []byte("timeout")) {
		t.Fatal("missing or unsafe live error record")
	}
	for i := 0; i < 1100; i++ {
		launch.ReviewEvent("stderr", "DEBUG service=llm")
	}
	data, err = os.ReadFile(path)
	if err != nil || bytes.Count(data, []byte("\n")) != 1025 || !bytes.Contains(data, []byte(`"truncated":true`)) {
		t.Fatal("unbounded diagnostics")
	}
}

func TestOpenCodeReviewContinuation(t *testing.T) {
	f := automaticOpenCodeFixture(t, "res")
	f.selectRequest(t, `{"model":"provider/test-model"}`)
	code, out := invokeAutomaticOpenCode(context.Background(), f, func(int, int64) time.Duration { return 0 }, "--label", "review", "--wait")
	chain := openCodeChain(t, out)
	if code != 0 || len(chain) != 3 {
		t.Fatalf("exit %d, turns %d", code, len(chain))
	}
	j, err := store.Open(f.journal, store.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	for _, id := range chain {
		row, err := j.GetExecution(context.Background(), id)
		if err != nil || row.ReviewLog == "" {
			t.Fatal("missing review log")
		}
		data, err := os.ReadFile(row.ReviewLog)
		if err != nil || bytes.Contains(data, []byte("private-")) || bytes.Contains(data, []byte("recovered answer")) {
			t.Fatal("unsafe diagnostics")
		}
	}
}

func reviewAfterContinuationFixture(t *testing.T, turns, action string) delegateFixture {
	t.Helper()
	f := automaticOpenCodeFixture(t, turns)
	f.selectRequest(t, `{"model":"provider/test-model"}`)
	path := filepath.Join(f.root, "cursor-agent")
	script := string(mustRead(t, path))
	script = strings.Replace(script, `case "$step" in`, `if [ "$step" -gt `+strconv.Itoa(len(turns))+` ]; then
 case " $* " in *" --session "*) exit 25;; esac
 [ "$instruction" = private-original-task ] || exit 27
 echo '{"type":"step_start","sessionID":"ses_fresh","part":{"type":"step-start"}}'
 `+action+`
fi
case "$step" in`, 1)

	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestOpenCodeReviewTimeoutAfterContinuation(t *testing.T) {
	f := reviewAfterContinuationFixture(t, "reu", "exec sleep 30")
	code, out := invokeAutomaticOpenCode(context.Background(), f, func(int, int64) time.Duration { return 0 },
		"--label", "review", "--wait", "--timeout", "2s")
	problem := decodeDelegateDiagnostic(t, out)
	chain := openCodeChain(t, out)
	if code != output.ExitCodeFor(output.CodeTimeout) || problem.Code != output.CodeTimeout ||
		len(chain) != 4 || problem.Details["execution_id"] != chain[0].String() || f.launches(t) != len(chain) {
		t.Fatalf("exit %d: %s", code, out)
	}
	j, err := store.Open(f.journal, store.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	for i, id := range chain {
		row, err := j.GetExecution(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 && row.RetryOf != nil || i > 0 && (row.RetryOf == nil || *row.RetryOf != chain[i-1]) {
			t.Fatalf("wrong recovery chain %v", chain)
		}
		if i == len(chain)-1 && row.State != model.StateCancelled {
			t.Fatalf("retry state %s", row.State)
		}
	}
}

func TestOpenCodeReviewUnknownAfterContinuation(t *testing.T) {
	for _, turns := range []string{"ru", "eu", "reu"} {
		t.Run(turns, func(t *testing.T) {
			f := reviewAfterContinuationFixture(t, turns, "exit 1")
			code, out := invokeAutomaticOpenCode(context.Background(), f, func(int, int64) time.Duration { return 0 }, "--label", "review", "--wait")
			chain := openCodeChain(t, out)
			if code == 0 || len(chain) != len(turns)+1 || f.launches(t) != len(chain) {
				t.Fatalf("exit %d, launches %d", code, f.launches(t))
			}
			j, err := store.Open(f.journal, store.Options{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			defer j.Close()
			root, err := j.GetExecution(context.Background(), chain[0])
			if err != nil || root.Delegation == nil {
				t.Fatal("missing original review")
			}
			retry, err := j.GetExecution(context.Background(), chain[len(turns)])
			if err != nil || retry.Delegation == nil || retry.Delegation.Continuation != nil || retry.AutoContinuationOf != nil ||
				retry.Delegation.RequestSHA256 != root.Delegation.RequestSHA256 || nativeSessionID(retry) != "ses_fresh" {
				t.Fatal("expected a fresh review with the original task")
			}
		})
	}
}

func TestOpenCodeReviewPool(t *testing.T) {
	f := newOpenCodeDelegateFixture(t)
	t.Setenv("MULTICA_TASK_ID", "")
	var cfg map[string]any
	if err := json.Unmarshal(mustRead(t, f.config), &cfg); err != nil {
		t.Fatal(err)
	}
	profile := cfg["profiles"].(map[string]any)["test"].(map[string]any)
	candidate := map[string]any{"harness": "opencode", "model": "zai/glm-5.3", "account": "test", "executable": filepath.Join(f.root, "opencode")}
	profile["capacity"] = map[string]any{
		"file":  filepath.Join(f.root, "capacity.json"),
		"pools": map[string]any{"review": map[string]any{"candidates": []any{candidate}}},
	}
	profile["routing_policy"] = map[string]any{
		"schema_version": 1,
		"work_types":     map[string]any{"review": map[string]any{"pools": []string{"review"}, "task_length": "short"}},
	}
	t.Setenv("AGENTCTL_ROUTE_OVERRIDES", filepath.Join(f.root, "overrides.json"))
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.config, data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, request := range []string{
		`{"schema_version":1,"request_key":"review-pool","selector":{"pool":" Review "}}`,
		`{"schema_version":1,"request_key":"review-work","selector":{"work":"review"}}`,
	} {
		if err := os.WriteFile(f.request, []byte(request), 0600); err != nil {
			t.Fatal(err)
		}
		code, out := f.invoke("fixture-prompt", "--wait")
		if code != 0 || !strings.Contains(out, `"review_log"`) {
			t.Fatalf("review pool exit %d for %s: %s", code, request, out)
		}
	}
}
