package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Git-on-my-level/agentctl/internal/store"
)

func TestOpenCodeReview(t *testing.T) {
	for _, tc := range []struct {
		name, label, action string
		attempts            int
		success             bool
	}{
		{"recover", "patch-review", "recover", 2, true},
		{"bounded", "review", "fail", 2, false},
		{"ordinary", "implementation", "fail", 1, false},
		{"cancelled", "review", "cancel", 1, false},
		{"known", "review", "known", 1, false},
		{"deadline", "review", "sleep", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOpenCodeDelegateFixture(t)
			t.Setenv("MULTICA_TASK_ID", "")
			t.Setenv("TEST_REVIEW_ACTION", tc.action)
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
echo launch >> "$TEST_REVIEW_COUNT"
if [ "$TEST_REVIEW_ACTION" = sleep ]; then sleep 30; fi
if [ "$TEST_REVIEW_ACTION" = cancel ]; then exit 130; fi
if [ "$TEST_REVIEW_ACTION" = known ]; then echo 'permission denied' >&2; exit 1; fi
if [ "$TEST_REVIEW_ACTION" = recover ] && [ "$(wc -l < "$TEST_REVIEW_COUNT")" -gt 1 ]; then
  echo '{"type":"text","sessionID":"ses_second","part":{"type":"text","text":"answer","time":{"end":1}}}'
  echo '{"type":"step_finish","sessionID":"ses_second","part":{"type":"step-finish","reason":"stop","tokens":{"input":10}}}'
  exit 0
fi
echo '{"type":"step_finish","sessionID":"ses_first","part":{"type":"step-finish","reason":"stop","tokens":{"input":5}}}'
echo 'fixture-private timeout' >&2
exit 1
`
			if err := os.WriteFile(filepath.Join(f.root, "opencode"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			args := []string{"--label", tc.label}
			if tc.action == "sleep" {
				args = append(args, "--timeout", "500ms")
			}
			if tc.label != "implementation" {
				code, out := f.invoke("fixture-prompt", append(args, "--plan")...)
				expected := "15m0s"
				if tc.action == "sleep" {
					expected = "500ms"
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
			if tc.action != "sleep" {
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
				if row.RetryOf == nil && (tc.action == "fail" || tc.action == "recover") && !bytes.Contains(log, []byte(`"timeout_hint":true`)) {
					t.Fatal("missing timeout hint")
				}
				if row.SupersededBy == nil && !strings.Contains(out, row.ReviewLog) {
					t.Fatal("missing log reference")
				}
			}
			if tc.success {
				assertResultMatchesSchemaShape(t, out, "delegate-result.schema.json")
				chain := openCodeChain(t, out)
				if len(chain) != 2 {
					t.Fatal("expected two physical attempts")
				}
				var stdout, stderr bytes.Buffer
				app := testApp(&stdout, &stderr)
				j.Close()
				code := app.run(context.Background(), []string{"--config", f.config, "--journal", f.journal, "status", chain[0].String()})
				if code != 0 || !strings.Contains(stdout.String(), `"review_log"`) || !strings.Contains(stdout.String(), `"state":"completed"`) {
					t.Fatal("status omitted review diagnostics")
				}
			}
			if tc.success && total != 15 {
				t.Fatalf("input tokens %d", total)
			}
		})
	}
}
