package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/store"
	"github.com/Git-on-my-level/agentctl/internal/testutil"
)

// runCLI runs one invocation as the installed binary renders it.
func runCLI(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	a.inlineErrors = false
	code := a.run(context.Background(), args)
	return code, stdout.String(), stderr.String()
}

func TestHelpIsBoundedPlainTextWithoutState(t *testing.T) {
	state := filepath.Join(testutil.TempDir(t), "state")
	t.Setenv("AGENTCTL_STATE_HOME", state)
	for _, args := range [][]string{{"--help"}, {"-h"}, {"help"}, {}, {"--output", "json", "--help"}} {
		code, stdout, stderr := runCLI(t, args...)
		if code != 0 || stderr != "" || stdout != rootHelp || len(stdout) > 2048 {
			t.Fatalf("%v exit=%d bytes=%d stderr=%q", args, code, len(stdout), stderr)
		}
	}
	last := -1
	for _, command := range []string{"orient", "route", "delegate", "await", "result", "status", "doctor", "continue", "cancel", "inbox"} {
		at := strings.Index(rootHelp, "\n  "+command+" ")
		if at <= last {
			t.Fatalf("root help lists %s out of core-loop order", command)
		}
		last = at
	}
	for topic := range helpTopics() {
		words := strings.Fields(topic)
		for _, args := range [][]string{append([]string{"help"}, words...), append(slices.Clone(words), "--help"), append(slices.Clone(words), "-h")} {
			code, stdout, stderr := runCLI(t, args...)
			if code != 0 || stderr != "" || !strings.Contains(stdout, "Usage: ") || strings.HasPrefix(stdout, "{") || len(stdout) > 1536 {
				t.Errorf("%v exit=%d bytes=%d stderr=%q stdout=%.80q", args, code, len(stdout), stderr, stdout)
			}
		}
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("help touched state: %v", err)
	}
}

func TestDelegateHelpNamesTheRequestFlagsAndReference(t *testing.T) {
	_, stdout, _ := runCLI(t, "help", "delegate")
	for _, want := range []string{`"schema_version":1`, `"request_key"`, `"selector"`, "--cwd", "--request-json", "--request-file", "--prompt-file", "--prompt-stdin", "--plan", "--detach", "--wait", "--content", "agentctl help portable structured-delegation"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("delegate help omits %s", want)
		}
	}
}

func TestHelpCatalogIsJSONOnlyOnRequest(t *testing.T) {
	code, stdout, _ := runCLI(t, "help", "--all", "--json")
	var catalog struct {
		OK     bool `json:"ok"`
		Result struct {
			Commands []commandHelp `json:"commands"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(stdout), &catalog); code != 0 || err != nil || !catalog.OK || len(catalog.Result.Commands) != len(helpTopics()) {
		t.Fatalf("exit=%d err=%v commands=%d", code, err, len(catalog.Result.Commands))
	}
	if code, stdout, _ = runCLI(t, "examples"); code != 0 || !strings.Contains(stdout, `"delegate"`) || !strings.Contains(stdout, `"await"`) || !strings.Contains(stdout, `"result"`) || strings.Contains(stdout, `["agentctl","run"`) {
		t.Fatalf("examples exit=%d %s", code, stdout)
	}
}

func TestErrorsAreOneBoundedStderrLine(t *testing.T) {
	long := strings.Repeat("ünknown'\"", 200)
	for _, test := range []struct {
		args        []string
		code        int
		names, next string
	}{
		{[]string{"nosuch"}, 2, "nosuch", "agentctl help"},
		{[]string{"delgate"}, 2, "delgate", "agentctl help delegate"},
		{[]string{"help", "nosuch"}, 3, "nosuch", "agentctl help"},
		{[]string{"help", "delgate"}, 3, "delgate", "agentctl help delegate"},
		{[]string{"help", "portable", "structred-delegation"}, 3, "structred-delegation", "agentctl help portable structured-delegation"},
		{[]string{"--bogus"}, 2, "unknown flag: --bogus", "agentctl help"},
		{[]string{"recent", "--bogus"}, 2, "unknown recent flag: --bogus", "agentctl help recent"},
		{[]string{"recent", "--limit"}, 2, "--limit requires a value", "agentctl help recent"},
		{[]string{"inbox", "--bogus"}, 2, "unknown inbox flag: --bogus", "agentctl help inbox"},
		{[]string{"doctor", "--bogus"}, 2, "--bogus", "agentctl help doctor"},
		{[]string{"version", "--bogus"}, 2, "unknown version flag: --bogus", "agentctl help version"},
		{[]string{"route", "resolve", "--bogus"}, 2, "--bogus", "agentctl help route resolve"},
		{[]string{"knowledge", "--bogus"}, 2, "--bogus", "agentctl help knowledge"},
		{[]string{"--output", "text", "status"}, 2, "status", "agentctl help status"},
		{[]string{"status", "exec-nope"}, 2, "exec-nope", "agentctl help status"},
		{[]string{long}, 2, "", "agentctl help"},
		{[]string{"recent", "--" + long}, 2, "", "agentctl help recent"},
		{[]string{"help", long}, 3, "", "agentctl help"},
	} {
		code, stdout, stderr := runCLI(t, test.args...)
		if code != test.code || stdout != "" || len(stderr) > output.CompactErrorLimit || strings.Count(stderr, "\n") != 1 {
			t.Errorf("%.60q exit=%d stdout=%q bytes=%d stderr=%s", test.args, code, stdout, len(stderr), stderr)
			continue
		}
		var fields map[string]any
		if err := json.Unmarshal([]byte(stderr), &fields); err != nil || len(fields) != 5 {
			t.Errorf("%.60q err=%v fields=%v", test.args, err, fields)
			continue
		}
		if !strings.Contains(fields["message"].(string), test.names) || fields["next"] != test.next || fields["write_sent"] != false || fields["retryable"] != false {
			t.Errorf("%.60q stderr=%s", test.args, stderr)
		}
	}
}

func TestExplainPrintsTheFullErrorDocumentOnStderr(t *testing.T) {
	code, stdout, stderr := runCLI(t, "--explain", "nosuch")
	var document output.ErrorDocument
	if err := json.Unmarshal([]byte(stderr), &document); code != 2 || stdout != "" || err != nil || document.Error.ExitCode != 2 || document.Error.Details["command"] != "nosuch" {
		t.Fatalf("exit=%d stdout=%q err=%v stderr=%s", code, stdout, err, stderr)
	}
}

func TestErrorReportsWhetherAWriteWasSent(t *testing.T) {
	journal := filepath.Join(testutil.TempDir(t), "state", "journal.db")
	failing := []string{"--journal", journal, "run", "--adapter", "generic-process", "--timeout", "500ms", "--", "/bin/sleep", "5"}
	for _, test := range []struct {
		args []string
		want bool
	}{
		{append(slices.Clone(failing[:3]), append([]string{"--bogus"}, failing[3:]...)...), false},
		{failing, true},
	} {
		code, _, stderr := runCLI(t, test.args...)
		var line output.CompactError
		if err := json.Unmarshal([]byte(stderr), &line); code == 0 || err != nil || line.WriteSent != test.want {
			t.Errorf("%v exit=%d err=%v stderr=%s", test.args, code, err, stderr)
		}
	}
}

func TestBareReferenceCommandsList(t *testing.T) {
	for command, want := range map[string]string{"schema": `"name":"delegate-request"`, "portable": "structured-delegation"} {
		if code, stdout, stderr := runCLI(t, command); code != 0 || stderr != "" || !strings.Contains(stdout, want) {
			t.Errorf("%s exit=%d stderr=%s stdout=%.200s", command, code, stderr, stdout)
		}
	}
}

func TestAdmissionStatusTextIsNeverEmpty(t *testing.T) {
	root := testutil.TempDir(t)
	config := filepath.Join(root, "config.json")
	if err := os.WriteFile(config, []byte(`{"schema_version":1,"default_profile":"p","profiles":{"p":{}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := runCLI(t, "--config", config, "--journal", filepath.Join(root, "journal.db"), "--output", "text", "admission", "status")
	if code != 0 || stdout != "admission.status buckets=0\n" {
		t.Fatalf("exit=%d stdout=%q stderr=%s", code, stdout, stderr)
	}
}

func TestDoctorShowsAgentPreferencesOnlyWhenVerbose(t *testing.T) {
	bundle, base := cliBundle(t), filepath.Join(testutil.TempDir(t), "missing-config.json")
	for _, verbose := range []bool{false, true} {
		args := []string{"--config", base, "--config-bundle", bundle, "--profile", "private", "doctor", "--static"}
		if verbose {
			args = append(args, "--verbose")
		}
		if code, stdout, stderr := runCLI(t, args...); code != 0 || strings.Contains(stdout, `"agent_preferences"`) != verbose {
			t.Errorf("verbose=%v exit=%d stderr=%s stdout=%s", verbose, code, stderr, stdout)
		}
	}
}

func TestHelpIsFast(t *testing.T) {
	started := time.Now()
	runCLI(t, "help", "delegate")
	if elapsed := time.Since(started); elapsed > 200*time.Millisecond {
		t.Fatalf("help took %s", elapsed)
	}
}

func TestHelpIgnoresMalformedBusyBudget(t *testing.T) {
	for _, args := range [][]string{{"delegate", "--help"}, {"delegate", "-h"}, {"route", "resolve", "--help"}, {"help", "delegate"}, {"--help"}, {"portable"}, {"--journal-busy-budget", "bad", "delegate", "--help"}} {
		var stdout, stderr bytes.Buffer
		a := testApp(&stdout, &stderr)
		a.inlineErrors = false
		a.getenv = func(key string) string {
			if key == journalBusyBudgetEnv {
				return "bad"
			}
			return ""
		}
		if code := a.run(t.Context(), args); code != 0 || stderr.Len() != 0 || !strings.Contains(stdout.String(), "Usage: ") {
			t.Errorf("%v exit=%d stderr=%s", args, code, &stderr)
		}
	}
}

func TestAwaitErrorReportsItsAcknowledgement(t *testing.T) {
	for _, command := range [][]string{{"await"}, {"await-any", "--execution"}} {
		for _, state := range []struct {
			name string
			code output.Code
			exit int
			run  []string
		}{
			{"failed", output.CodeExecutionFailed, 11, []string{"--", "/bin/sh", "-c", "exit 3"}},
			{"cancelled", output.CodeExecutionCancelled, 12, []string{"--timeout", "500ms", "--", "/bin/sleep", "5"}},
		} {
			for _, ackFails := range []bool{false, true} {
				t.Run(command[0]+"/"+state.name+"/"+map[bool]string{false: "acknowledged", true: "refused"}[ackFails], func(t *testing.T) {
					journal := filepath.Join(testutil.TempDir(t), "state", "journal.db")
					runCLI(t, append([]string{"--journal", journal, "run", "--adapter", "generic-process"}, state.run...)...)
					opened, err := store.Open(journal, store.Options{ReadOnly: true})
					if err != nil {
						t.Fatal(err)
					}
					executions, err := opened.ListExecutions(t.Context(), false)
					opened.Close()
					if err != nil || len(executions) != 1 {
						t.Fatalf("executions=%d err=%v", len(executions), err)
					}
					id := executions[0].ID.String()
					if ackFails {
						// A live reader shares the journal with await's reads and
						// keeps the acknowledgement's writer out.
						if opened, err = store.Open(journal, store.Options{ReadOnly: true}); err != nil {
							t.Fatal(err)
						}
					}
					code, stdout, stderr := runCLI(t, append(append([]string{"--journal", journal, "--journal-busy-budget", "100ms"}, command...), id)...)
					var line output.CompactError
					if err := json.Unmarshal([]byte(stderr), &line); code != state.exit || stdout != "" || err != nil || strings.Count(stderr, "\n") != 1 || len(stderr) > output.CompactErrorLimit {
						t.Fatalf("exit=%d stdout=%q err=%v stderr=%s", code, stdout, err, stderr)
					}
					if line.Code != state.code || line.WriteSent == ackFails || strings.Contains(line.Message, "acknowledgement failed") != ackFails {
						t.Fatalf("stderr=%s", stderr)
					}
					if ackFails {
						opened.Close()
					}
					if _, listed, _ := runCLI(t, "--journal", journal, "recent", "--unreconciled"); strings.Contains(listed, id) != ackFails {
						t.Fatalf("unreconciled=%s", listed)
					}
				})
			}
		}
	}
}
