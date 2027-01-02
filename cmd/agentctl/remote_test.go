package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/store"
)

const remoteTestID = "exec-abandon-abandon-abandon-abandon-abandon-aisle"
const remoteNextID = "exec-zoo-zoo-zoo-zoo-zoo-wish"
const remoteTestHost = "host-yard-total-plastic-uncover-drip-angry"

type remoteFixture struct{ delegateFixture }

func newRemoteFixture(t *testing.T) remoteFixture {
	t.Helper()
	f := remoteFixture{newDelegateFixture(t, delegateSuccessScript)}
	f.selectRequest(t, `{"family":"grok","host":"remote"}`)
	cfg, err := config.Load(f.config)
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Profiles["test"]
	p.Route.SSHHosts = map[string]string{"other-workstation": "operator@ssh-alias"}
	cfg.Profiles["test"] = p
	body, _ := json.Marshal(cfg)
	if err := os.WriteFile(f.config, body, 0600); err != nil {
		t.Fatal(err)
	}
	f.writeJSON(t, "receipt", map[string]any{"id": remoteTestID, "origin_host_id": remoteTestHost, "state": "running", "resolved": model.DelegationTarget{Harness: "cursor", Family: "grok", Model: "remote-only-model", Host: "other-workstation", Authority: model.AuthorityNative}, "provenance": map[string]any{"configuration_sha256": "sha256:" + strings.Repeat("b", 64), "defaulted": []string{"model"}}})
	f.writeJSON(t, "next", map[string]any{"id": remoteNextID, "origin_host_id": remoteTestHost, "state": "running", "resolved": model.DelegationTarget{Harness: "cursor", Family: "grok", Model: "remote-only-model", Host: "other-workstation", Authority: model.AuthorityNative}, "provenance": map[string]any{"configuration_sha256": "sha256:" + strings.Repeat("b", 64), "defaulted": []string{"model"}}, "continuation": map[string]any{"mode": "native", "native_session_reused": true}})
	f.writeJSON(t, "terminal", map[string]any{"id": remoteTestID, "origin_host_id": remoteTestHost, "state": "completed", "liveness": "exited"})
	f.writeOutcome(t, model.StateCompleted)
	f.writeJSON(t, "plan", map[string]any{"plan": true, "resolved": map[string]any{"host": "other-workstation"}, "id": remoteTestID, "reused": true})
	script := `#!/bin/sh
set -eu
cd ` + shellQuote(f.root) + `
printf '%s\n' "$@" >> ssh-argv
while [ "$1" = -o ]; do shift 2; done
if [ -f fail ]; then cat diagnostic >&2; cat fail-output; exit "$(cat fail)"; fi
case "$3" in
 *"'await'"*) touch source-ack ;;
 *"'result'"*) case "$3" in *"'--no-acknowledge'"*) ;; *) touch source-ack ;; esac ;;
esac
case "$3" in
 umask*) TMPDIR="$PWD" /bin/sh -c "$3" ;;
 *"'--ssh-check-route'"*) cat >/dev/null; echo '{"ok":true,"schema_version":1,"result":{"route_checked":true}}' ;;
 *"'delegate'"*)
  printf '%s' "$3" > launch-command
  cat > delegated-prompt
  echo attempt >> attempts
  if [ ! -f launched ]; then echo launch > launched; fi
  case "$3" in *"'--plan'"*) cat plan ;; *) cat receipt ;; esac ;;
 *"'continue'"*) cat > continued-prompt; cat next ;;
 *"'await'"*) cat terminal ;;
 *"'status'"*) cat terminal ;;
 *"'result'"*) cat result ;;
 *) exit 99 ;;
esac
`
	path := filepath.Join(f.root, "fake-ssh")
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENTCTL_SSH", path)
	return f
}
func (f remoteFixture) stagedRequest(t *testing.T) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(f.root, "agentctl-delegate.*", "request.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("expected one private staged request: files=%v err=%v", files, err)
	}
	return files[0]
}
func (f remoteFixture) writeJSON(t *testing.T, name string, value any) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"ok": true, "schema_version": 1, "result": value})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.root, name), body, 0600); err != nil {
		t.Fatal(err)
	}
}
func (f remoteFixture) writeOutcome(t *testing.T, state model.State) {
	f.writeOutcomeFor(t, state, "cursor")
}
func (f remoteFixture) writeOutcomeFor(t *testing.T, state model.State, source string) {
	t.Helper()
	id, _ := ids.ParseExecutionID(remoteTestID)
	outcome := model.Outcome{SchemaVersion: 1, ExecutionID: id, Revision: 1, State: state, Availability: model.OutcomeStored, RecordedAt: time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC), Source: source, ResultRef: "agentctl://" + remoteTestHost + "/" + remoteTestID}
	if state == model.StateCompleted {
		text := "remote verified answer\n"
		outcome.Content = &model.OutcomeContent{MediaType: "text/plain", Source: "native_result", Text: text, Preview: text, Bytes: len(text), SHA256: sha256Digest([]byte(text))}
	} else {
		outcome.Failure = &model.OutcomeFailure{Code: "native_error", Kind: "execution", Source: source, Message: "native execution failed"}
	}
	f.writeJSON(t, "result", map[string]any{"outcome": outcome})
}
func (f remoteFixture) invoke(prompt string, extra ...string) (int, string) {
	args := []string{"delegate", "--cwd", f.root, "--request-file", f.request, "--prompt-stdin"}
	return f.command(prompt, append(args, extra...)...)
}
func (f remoteFixture) command(stdin string, args ...string) (int, string) {
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	a.stdin = strings.NewReader(stdin)
	argv := append([]string{"--config", f.config, "--journal", f.journal}, args...)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	code := a.run(ctx, argv)
	return code, stdout.String()
}
func remoteLocalID(t *testing.T, out string) string {
	t.Helper()
	var doc struct {
		Result struct {
			ID string `json:"id"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil || doc.Result.ID == "" {
		t.Fatal(out)
	}
	return doc.Result.ID
}
func (f remoteFixture) execution(t *testing.T, id string) model.Execution {
	t.Helper()
	parsed, err := ids.ParseExecutionID(id)
	if err != nil {
		t.Fatal(err)
	}
	journal, err := store.Open(f.journal, store.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	e, err := journal.GetExecution(context.Background(), parsed)
	if err != nil {
		t.Fatal(err)
	}
	return e
}
func TestRemoteDelegateLifecycle(t *testing.T) {
	f := newRemoteFixture(t)
	prompt := "private prompt: ' $()\nexact bytes"
	code, out := f.invoke(prompt, "--label", "remote.test", "--timeout", "2m")
	if code != 0 {
		t.Fatalf("%d %s", code, out)
	}
	local := remoteLocalID(t, out)
	if local == remoteTestID || !strings.Contains(out, `"execution_id":"`+remoteTestID+`"`) {
		t.Fatal(out)
	}
	e := f.execution(t, local)
	if !e.RemoteForwarded() || e.Delegation.NativePlan != nil || e.Workspace != nil || e.Delegation.Resolved.Model != "remote-only-model" || e.Delegation.Resolved.Host != "other-workstation" {
		t.Fatalf("%+v", e)
	}
	for _, item := range []struct{ path, want string }{{filepath.Join(f.root, "delegated-prompt"), prompt}, {f.stagedRequest(t), string(mustRead(t, f.request))}} {
		if got := string(mustRead(t, item.path)); got != item.want {
			t.Fatalf("%s=%q", item.path, got)
		}
	}
	argv := string(mustRead(t, filepath.Join(f.root, "ssh-argv")))
	for _, want := range []string{"operator@ssh-alias", "cd " + shellQuote(*e.CWD), "agentctl-delegate.", "'--prompt-stdin' '--detach'", "'--label' 'remote.test'", "'--timeout' '2m0s'"} {
		if !strings.Contains(argv, want) {
			t.Fatalf("missing %s: %s", want, argv)
		}
	}
	if strings.Contains(string(mustRead(t, f.journal)), prompt) {
		t.Fatal("prompt in journal")
	}
	code, out = f.invoke(prompt, "--label", "remote.test", "--timeout", "2m")
	if code != 0 || remoteLocalID(t, out) != local || !strings.Contains(out, `"reused":true`) {
		t.Fatalf("%d %s", code, out)
	}
	if strings.Count(string(mustRead(t, filepath.Join(f.root, "attempts"))), "attempt") != 2 || string(mustRead(t, filepath.Join(f.root, "launched"))) != "launch\n" {
		t.Fatal("replay did not re-use admission")
	}
	code, out = f.command("", "recent")
	if code != 0 || !strings.Contains(out, local) || !strings.Contains(out, "other-workstation") {
		t.Fatalf("recent: %d %s", code, out)
	}
	before := mustRead(t, f.journal)
	code, out = f.command("", "status", local)
	if code != 0 || remoteLocalID(t, out) != local || !strings.Contains(out, `"state":"completed"`) {
		t.Fatalf("status: %d %s", code, out)
	}
	if !strings.Contains(out, `"argv":["agentctl","await"`) || strings.Contains(out, `"argv":["agentctl","result"`) {
		t.Error("status must offer await before collection")
	}
	item, ok := projectInbox(e, time.Now(), time.Minute, store.AcknowledgementIndex{}, output.JSON)
	if !ok || len(item.NextActions) == 0 || item.NextActions[0].Argv[1] != "await" {
		t.Error("missing remote collection action")
	}
	if !bytes.Equal(before, mustRead(t, f.journal)) || f.execution(t, local).State.Terminal() {
		t.Fatal("status changed local state")
	}
	code, out = f.command("", "await", local, "--content", "--timeout", "20s")
	if code != 0 || out != "remote verified answer\n" {
		t.Fatalf("await: %d %s", code, out)
	}
	if f.execution(t, local).State != model.StateCompleted {
		t.Fatal("terminal not recorded")
	}
	journal, err := store.Open(f.journal, store.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	_, err = journal.GetAcknowledgement(context.Background(), e.ID)
	journal.Close()
	if err != nil {
		t.Fatal("not acknowledged", err)
	}
	code, out = f.command("follow-up bytes", "continue", local, "--request-key", "round-two", "--prompt-stdin")
	if code != 0 {
		t.Fatalf("continue: %d %s", code, out)
	}
	next := f.execution(t, remoteLocalID(t, out))
	if !next.RemoteForwarded() || next.Delegation.RemotePlan.ExecutionID.String() != remoteNextID || len(next.Supersedes) != 1 || next.Supersedes[0].String() != local {
		t.Fatalf("%+v", next)
	}
	if got := string(mustRead(t, filepath.Join(f.root, "continued-prompt"))); got != "follow-up bytes" {
		t.Fatal(got)
	}
	// Every step (staging, admission, status, await, result, continuation)
	// must carry the transport liveness options, ahead of the destination.
	argv = string(mustRead(t, filepath.Join(f.root, "ssh-argv")))
	destination := "--\noperator@ssh-alias\n"
	options := "-o\nBatchMode=yes\n-o\nConnectTimeout=10\n-o\nServerAliveInterval=10\n-o\nServerAliveCountMax=3\n"
	if calls := strings.Count(argv, destination); calls < 6 || strings.Count(argv, options+destination) != calls {
		t.Fatalf("SSH steps missing transport liveness options: %s", argv)
	}
}
func TestRemoteDelegatePoolDoesNotSelectLocally(t *testing.T) {
	f := newRemoteFixture(t)
	f.selectRequest(t, `{"pool":"implement","host":"remote"}`)
	code, out := f.invoke("pool task")
	if code != 0 {
		t.Fatalf("%d %s", code, out)
	}
	if !strings.Contains(string(mustRead(t, f.stagedRequest(t))), `"pool":"implement"`) {
		t.Fatal("selector changed")
	}
	for _, path := range []string{f.count, f.probe} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("local runtime touched: %s", path)
		}
	}
}
func TestRemoteDelegateFailures(t *testing.T) {
	for _, tc := range []struct {
		name, exit, body, diagnostic string
		retry                        bool
		code                         int
	}{
		{"connection", "255", "", "remote_failure", true, 11},
		{"missing", "127", "", "delegate_remote_agentctl_missing", false, 6},
		{"cwd", "2", `{"ok":false,"schema_version":1,"error":{"code":"usage","message":"working directory must exist","retryable":false,"exit_code":2,"details":{"diagnostic_code":"delegate_invalid_cwd"},"next_actions":[]}}`, "delegate_invalid_cwd", false, 2},
		{"garbage", "0", "garbage", "delegate_remote_receipt_invalid", false, 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRemoteFixture(t)
			for name, body := range map[string]string{"fail": tc.exit, "fail-output": tc.body, "diagnostic": "remote diagnostic tail"} {
				if err := os.WriteFile(filepath.Join(f.root, name), []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			// Fail launch rather than the staging call for receipt tests.
			script := string(mustRead(t, filepath.Join(f.root, "fake-ssh")))
			script = strings.Replace(script, "if [ -f fail ]; then", `if [ -f fail ] && [ "${3#umask}" = "$3" ]; then`, 1)
			if err := os.WriteFile(filepath.Join(f.root, "fake-ssh"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			code, out := f.invoke("task")
			if code != tc.code || !strings.Contains(out, tc.diagnostic) || !strings.Contains(out, "remote diagnostic tail") || !strings.Contains(out, fmtRetry(tc.retry)) {
				t.Fatalf("%d %s", code, out)
			}
			if _, err := os.Stat(f.journal); !os.IsNotExist(err) {
				t.Fatal("failure created local execution")
			}
		})
	}
}
func fmtRetry(v bool) string {
	if v {
		return `"retryable":true`
	}
	return `"retryable":false`
}
func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestRemoteWaitAndRepairExclusion(t *testing.T) {
	f := newRemoteFixture(t)
	code, out := f.invoke("task", "--wait", "--content", "--require-result-source", "native_result", "--min-result-bytes", "4")
	if code != 0 || out != "remote verified answer\n" {
		t.Fatalf("%d %s", code, out)
	}
	code, out = f.command("", "recent")
	if code != 0 {
		t.Fatal(out)
	}
	var doc struct {
		Result struct {
			Executions []model.Execution `json:"executions"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil || len(doc.Result.Executions) != 1 {
		t.Fatal(out)
	}
	e := f.execution(t, doc.Result.Executions[0].ID.String())
	acks := store.AcknowledgementIndex{}
	if _, ok := projectInbox(e, time.Now(), time.Minute, acks, output.JSON); ok {
		t.Fatal("remote in inbox")
	}
	report := classifyReconcile([]model.Execution{e}, acks, e.OriginHostID, time.Now(), reconcileOptions{}, func(processIdentity) processProof { t.Fatal("remote process probe"); return processProof{} })
	if len(report.Collect.Executions) != 0 || len(report.Unproven) != 0 {
		t.Fatalf("remote reconcile: %+v", report)
	}
}
func TestResolveRemoteHost(t *testing.T) {
	profile := config.Profile{Route: &config.Route{ThisHost: "here", Hosts: map[string]string{"studio": "there"}, SSHHosts: map[string]string{"there": "user@alias"}}}
	host, local, err := resolveDelegateHost(" STUDIO ", profile)
	if err != nil || local || host != "there" || sshDestination(profile, host) != "user@alias" {
		t.Fatalf("%s %v %v", host, local, err)
	}
	if sshDestination(config.Profile{}, host) != "there" {
		t.Fatal("default destination")
	}
	if _, _, err := resolveDelegateHost("missing", profile); err == nil {
		t.Fatal("unresolved host")
	}
	profile.Route.Hosts["there"] = "elsewhere"
	if _, _, err := resolveDelegateHost("there", profile); err == nil || err.Code != output.CodeAmbiguousReference {
		t.Fatal("ambiguous host", err)
	}
}

func TestRemotePlanAndMulticaBoundary(t *testing.T) {
	f := newRemoteFixture(t)
	code, out := f.invoke("task", "--plan")
	if code != 0 || !strings.Contains(out, `"request_staged":true`) || !strings.Contains(out, `"plan":true`) {
		t.Fatalf("%d %s", code, out)
	}
	if _, err := os.Stat(f.journal); !os.IsNotExist(err) {
		t.Fatal("plan journaled admission")
	}
	if strings.Contains(out, `"id":"`+remoteTestID+`"`) || !strings.Contains(out, `"remote_id":"`+remoteTestID+`"`) {
		t.Fatal("remote plan leaked a caller handle", out)
	}
	if !strings.Contains(string(mustRead(t, filepath.Join(f.root, "ssh-argv"))), "'--plan'") {
		t.Fatal("plan not forwarded")
	}
	before := mustRead(t, filepath.Join(f.root, "ssh-argv"))
	code, out = f.invoke("task", "--authority", "multica")
	if code != 5 || !strings.Contains(out, "delegate_multica_result_unavailable") {
		t.Fatalf("%d %s", code, out)
	}
	if !bytes.Equal(before, mustRead(t, filepath.Join(f.root, "ssh-argv"))) {
		t.Fatal("Multica used SSH")
	}
}

func TestRemoteLostReceiptReplay(t *testing.T) {
	f := newRemoteFixture(t)
	script := string(mustRead(t, filepath.Join(f.root, "fake-ssh")))
	script = strings.Replace(script, "cat receipt", `if [ ! -f dropped ]; then touch dropped; echo lost-receipt >&2; exit 255; fi; cat receipt`, 1)
	if err := os.WriteFile(filepath.Join(f.root, "fake-ssh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	code, out := f.invoke("exact same task")
	if code != 11 || !strings.Contains(out, `"retryable":true`) {
		t.Fatalf("%d %s", code, out)
	}
	if _, err := os.Stat(f.journal); !os.IsNotExist(err) {
		t.Fatal("lost receipt journaled unproven admission")
	}
	code, out = f.invoke("exact same task")
	if code != 0 {
		t.Fatalf("%d %s", code, out)
	}
	if string(mustRead(t, filepath.Join(f.root, "launched"))) != "launch\n" {
		t.Fatal("duplicate launch")
	}
	code, out = f.invoke("different task")
	if code != 8 {
		t.Fatalf("changed input: %d %s", code, out)
	}
}

func TestRemoteFailedAwaitAcknowledgesLocally(t *testing.T) {
	f := newRemoteFixture(t)
	code, out := f.invoke("task")
	if code != 0 {
		t.Fatal(out)
	}
	local := remoteLocalID(t, out)
	f.writeJSON(t, "terminal", map[string]any{"id": remoteTestID, "origin_host_id": remoteTestHost, "state": "failed", "liveness": "exited"})
	f.writeOutcome(t, model.StateFailed)
	script := string(mustRead(t, filepath.Join(f.root, "fake-ssh")))
	failure := `{"ok":false,"schema_version":1,"error":{"code":"execution_failed","message":"remote failed","retryable":false,"exit_code":11,"details":{"diagnostic_code":"upstream_native_error"},"next_actions":[]}}`
	script = strings.Replace(script, `*"'await'"*) cat terminal ;;`, `*"'await'"*) printf '%s' `+shellQuote(failure)+`; exit 11 ;;`, 1)
	if err := os.WriteFile(filepath.Join(f.root, "fake-ssh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	code, out = f.command("", "await", local, "--content")
	if code != 11 || !strings.Contains(out, "upstream_native_error") || !strings.Contains(out, local) {
		t.Fatalf("%d %s", code, out)
	}
	e := f.execution(t, local)
	if e.State != model.StateFailed {
		t.Fatal(e.State)
	}
	journal, err := store.Open(f.journal, store.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	if _, err := journal.GetAcknowledgement(context.Background(), e.ID); err != nil {
		t.Fatal("failed outcome not acknowledged", err)
	}
}

func TestRemoteIdentityMismatchAndLocalCancel(t *testing.T) {
	f := newRemoteFixture(t)
	code, out := f.invoke("task")
	if code != 0 {
		t.Fatal(out)
	}
	local := remoteLocalID(t, out)
	before := mustRead(t, f.journal)
	f.writeJSON(t, "terminal", map[string]any{"id": remoteNextID, "origin_host_id": remoteTestHost, "state": "completed"})
	code, out = f.command("", "status", local)
	if code != 11 || !strings.Contains(out, "delegate_remote_receipt_invalid") {
		t.Fatalf("%d %s", code, out)
	}
	code, out = f.command("", "cancel", local, "--orphan-if-gone")
	if code != 5 || !strings.Contains(out, "remote_cancel_unavailable") {
		t.Fatalf("%d %s", code, out)
	}
	if !bytes.Equal(before, mustRead(t, f.journal)) {
		t.Fatal("invalid remote status/cancel changed local journal")
	}
}

func TestRemoteHelpAndSchemas(t *testing.T) {
	for _, name := range []string{"delegate", "status", "await", "continue"} {
		help := helpTopics()[name]
		body, _ := json.Marshal(help)
		if !strings.Contains(string(body), "SSH") {
			t.Fatalf("%s help omits SSH disclosure", name)
		}
	}
	for _, name := range []string{"delegate-result.schema.json", "continue-result.schema.json", "execution.schema.json", "recent-result.schema.json"} {
		body := mustRead(t, filepath.Join(schemaRepositoryRoot(t), "schemas", name))
		if !strings.Contains(string(body), `"remote"`) {
			t.Fatalf("%s lacks remote contract", name)
		}
	}
	body := mustRead(t, filepath.Join(schemaRepositoryRoot(t), "schemas", "config-bundle.schema.json"))
	if !strings.Contains(string(body), `"ssh_hosts"`) {
		t.Fatal("config schema omits ssh_hosts")
	}
}

func TestRemoteConcurrentReplayAndCollection(t *testing.T) {
	f := newRemoteFixture(t)
	var wg sync.WaitGroup
	outs := make([]string, 2)
	codes := make([]int, 2)
	for i := range outs {
		wg.Add(1)
		go func(i int) { defer wg.Done(); codes[i], outs[i] = f.invoke("concurrent task") }(i)
	}
	wg.Wait()
	for i, code := range codes {
		if code != 0 {
			t.Fatalf("%d: %d %s", i, code, outs[i])
		}
	}
	// Each invocation must retain its own staging directory, with no shared
	// copy target or last-writer staging-path file in the fake transport.
	requests, err := filepath.Glob(filepath.Join(f.root, "agentctl-delegate.*", "request.json"))
	if err != nil || len(requests) != len(outs) {
		t.Fatalf("concurrent staging was not isolated: files=%v err=%v", requests, err)
	}
	for _, request := range requests {
		if !bytes.Equal(mustRead(t, request), mustRead(t, f.request)) {
			t.Fatalf("private staged request differs: %s", request)
		}
	}
	local := remoteLocalID(t, outs[0])
	if remoteLocalID(t, outs[1]) != local {
		t.Fatal("concurrent admissions made multiple local ids")
	}
	for i := range outs {
		wg.Add(1)
		go func(i int) { defer wg.Done(); codes[i], outs[i] = f.command("", "await", local, "--content") }(i)
	}
	wg.Wait()
	for i, code := range codes {
		if code != 0 || outs[i] != "remote verified answer\n" {
			t.Fatalf("%d: %d %s", i, code, outs[i])
		}
	}
}

func TestRemoteTerminalAdmissionCollectsMissingOutcome(t *testing.T) {
	f := newRemoteFixture(t)
	body := strings.Replace(string(mustRead(t, filepath.Join(f.root, "receipt"))), `"state":"running"`, `"state":"completed"`, 1)
	if err := os.WriteFile(filepath.Join(f.root, "receipt"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	code, out := f.invoke("already done")
	if code != 0 {
		t.Fatalf("%d %s", code, out)
	}
	local := remoteLocalID(t, out)
	if f.execution(t, local).State != model.StateCompleted {
		t.Fatal("receipt lost terminal state")
	}
	code, out = f.command("", "await", local, "--content")
	if code != 0 || out != "remote verified answer\n" {
		t.Fatalf("%d %s", code, out)
	}
}

func TestRemoteTerminalTransportFailureDoesNotAcknowledge(t *testing.T) {
	f := newRemoteFixture(t)
	body := strings.Replace(string(mustRead(t, filepath.Join(f.root, "receipt"))), `"state":"running"`, `"state":"completed"`, 1)
	if err := os.WriteFile(filepath.Join(f.root, "receipt"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	code, out := f.invoke("already done")
	if code != 0 {
		t.Fatal(out)
	}
	local := remoteLocalID(t, out)
	for name, value := range map[string]string{"fail": "255", "diagnostic": "connection lost", "fail-output": ""} {
		if err := os.WriteFile(filepath.Join(f.root, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	code, out = f.command("", "await", local, "--content")
	if code != 11 {
		t.Fatalf("%d %s", code, out)
	}
	e := f.execution(t, local)
	journal, err := store.Open(f.journal, store.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	if _, err := journal.GetAcknowledgement(context.Background(), e.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("transport failure acknowledged an undelivered result", err)
	}
}

func TestRemoteReplayFreezesDestinationAndRetainsLocalID(t *testing.T) {
	f := newRemoteFixture(t)
	code, out := f.invoke("frozen routing")
	if code != 0 {
		t.Fatal(out)
	}
	local := remoteLocalID(t, out)
	cfg, err := config.Load(f.config)
	if err != nil {
		t.Fatal(err)
	}
	profile := cfg.Profiles["test"]
	profile.Route.SSHHosts["other-workstation"] = "changed-destination"
	cfg.Profiles["test"] = profile
	body, _ := json.Marshal(cfg)
	if err := os.WriteFile(f.config, body, 0600); err != nil {
		t.Fatal(err)
	}
	code, out = f.invoke("frozen routing")
	if code != 0 || remoteLocalID(t, out) != local {
		t.Fatalf("%d %s", code, out)
	}
	if strings.Contains(string(mustRead(t, filepath.Join(f.root, "ssh-argv"))), "changed-destination") {
		t.Fatal("replay used changed routing")
	}
	for name, value := range map[string]string{"fail": "255", "diagnostic": "connection lost", "fail-output": ""} {
		if err := os.WriteFile(filepath.Join(f.root, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	code, out = f.invoke("frozen routing")
	if code != 11 || !strings.Contains(out, `"execution_id":"`+local+`"`) {
		t.Fatalf("%d %s", code, out)
	}
}

func TestRemoteCapacityDoesNotDebitLocalAccounts(t *testing.T) {
	f := newRemoteFixture(t)
	var doc map[string]any
	if err := json.Unmarshal(mustRead(t, filepath.Join(f.root, "receipt")), &doc); err != nil {
		t.Fatal(err)
	}
	receipt := doc["result"].(map[string]any)
	receipt["capacity"] = map[string]any{"pool": "implement", "mode": "priority", "account": "shared-name", "reason": "first_eligible", "facts_status": "missing", "considered": []any{map[string]any{"account": "shared-name", "model": "remote-only-model", "threshold": 0.95, "eligible": true, "recent_launches": 0}}}
	f.writeJSON(t, "receipt", receipt)
	f.selectRequest(t, `{"pool":"implement","host":"remote"}`)
	code, out := f.invoke("remote capacity")
	if code != 0 {
		t.Fatal(out)
	}
	e := f.execution(t, remoteLocalID(t, out))
	if strings.Contains(string(e.Delegation.Requested), `"pool"`) || e.Delegation.Capacity.Pool != "implement" {
		t.Fatal("pool journal projection is not rollback-safe", string(e.Delegation.Requested))
	}
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	counts, err := a.recentPoolLaunches(context.Background(), common{journalPath: f.journal}, time.Now(), time.Hour)
	if err != nil || len(counts) != 0 {
		t.Fatalf("remote work debited local accounts: %v %v", counts, err)
	}
}

func TestRemoteAwaitBoundsStalledSSH(t *testing.T) {
	for _, stage := range []string{"await", "result"} {
		t.Run(stage, func(t *testing.T) {
			f := newRemoteFixture(t)
			code, out := f.invoke("task")
			if code != 0 {
				t.Fatal(out)
			}
			local := remoteLocalID(t, out)
			before := mustRead(t, f.journal)
			path := filepath.Join(f.root, "fake-ssh")
			script := string(mustRead(t, path))
			// exec keeps the stalled subprocess owned by CommandContext, so
			// cancellation reaps it without leaving a sleeping shell child.
			script = strings.Replace(script, "case \"$3\" in", "case \"$3\" in\n *\"'"+stage+"'\"*) exec sleep 30 ;;", 1)
			if err := os.WriteFile(path, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			const timeout = 100 * time.Millisecond
			started := time.Now()
			code, out = f.command("", "await", local, "--timeout", timeout.String(), "--content")
			elapsed := time.Since(started)
			if code != output.ExitCodeFor(output.CodeTimeout) || !strings.Contains(out, "await deadline elapsed") || !strings.Contains(out, `"execution_id":"`+local+`"`) {
				t.Fatalf("exit=%d elapsed=%s output=%s", code, elapsed, out)
			}
			if elapsed > timeout+remoteAwaitReportGrace+time.Second {
				t.Fatalf("await exceeded its deadline and reporting grace: %s", elapsed)
			}
			if !bytes.Equal(before, mustRead(t, f.journal)) {
				t.Fatal("stalled collection changed or acknowledged local execution")
			}
		})
	}
}

func TestRemoteAdmissionPreservesReceiptLiveness(t *testing.T) {
	for _, tc := range []struct {
		receipt string
		want    model.Liveness
	}{
		{"alive", model.LivenessAlive},
		{"blocked", model.LivenessBlocked},
		{"", model.LivenessUnknown},
	} {
		t.Run(string(tc.want), func(t *testing.T) {
			f := newRemoteFixture(t)
			var document map[string]any
			if err := json.Unmarshal(mustRead(t, filepath.Join(f.root, "receipt")), &document); err != nil {
				t.Fatal(err)
			}
			receipt := document["result"].(map[string]any)
			if tc.receipt != "" {
				receipt["liveness"] = tc.receipt
			}
			f.writeJSON(t, "receipt", receipt)
			code, out := f.invoke("task")
			if code != 0 || !strings.Contains(out, `"liveness":"`+string(tc.want)+`"`) {
				t.Fatalf("%d %s", code, out)
			}
			local := remoteLocalID(t, out)
			if got := f.execution(t, local).Liveness; got != tc.want {
				t.Fatalf("stored liveness=%s want=%s", got, tc.want)
			}
			code, out = f.command("", "recent")
			if code != 0 || !strings.Contains(out, `"liveness":"`+string(tc.want)+`"`) {
				t.Fatalf("recent: %d %s", code, out)
			}
		})
	}
}

func TestRemoteDelegateAndContinueWaitBoundStalledSSH(t *testing.T) {
	for _, command := range []string{"delegate", "continue"} {
		for _, stage := range []string{"await", "status", "result"} {
			t.Run(command+"/"+stage, func(t *testing.T) {
				f := newRemoteFixture(t)
				var source string
				if command == "continue" {
					code, out := f.invoke("source task", "--wait")
					if code != 0 {
						t.Fatal(out)
					}
					source = remoteLocalID(t, out)
					for _, name := range []string{"terminal", "result"} {
						path := filepath.Join(f.root, name)
						body := strings.ReplaceAll(string(mustRead(t, path)), remoteTestID, remoteNextID)
						if err := os.WriteFile(path, []byte(body), 0600); err != nil {
							t.Fatal(err)
						}
					}
				}
				path := filepath.Join(f.root, "fake-ssh")
				script := string(mustRead(t, path))
				// Exec lets CommandContext reap the stall without orphaning a child.
				script = strings.Replace(script, "case \"$3\" in", "case \"$3\" in\n *\"'"+stage+"'\"*) exec sleep 30 ;;", 1)
				if stage == "status" {
					// A failed remote await needs a status lookup before collection.
					script = strings.Replace(script, `*"'await'"*) cat terminal ;;`, `*"'await'"*) printf '%s' '{"ok":false,"schema_version":1,"error":{"code":"execution_failed","message":"failed","retryable":false,"exit_code":11,"details":{},"next_actions":[]}}'; exit 11 ;;`, 1)
				}
				if err := os.WriteFile(path, []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
				const timeout = 100 * time.Millisecond
				started := time.Now()
				var code int
				var out string
				if command == "delegate" {
					code, out = f.invoke("task", "--wait", "--content", "--timeout", timeout.String())
				} else {
					code, out = f.command("next task", "continue", source, "--request-key", "bounded-next", "--prompt-stdin", "--wait", "--content", "--timeout", timeout.String())
				}
				finished := time.Now()
				elapsed := finished.Sub(started)
				if code != output.ExitCodeFor(output.CodeTimeout) || !strings.Contains(out, "await deadline elapsed") {
					t.Fatalf("exit=%d elapsed=%s output=%s", code, elapsed, out)
				}
				var document struct {
					Error struct {
						Details struct {
							ExecutionID string `json:"execution_id"`
						} `json:"details"`
					} `json:"error"`
				}
				if err := json.Unmarshal([]byte(out), &document); err != nil {
					t.Fatal(err)
				}
				execution := f.execution(t, document.Error.Details.ExecutionID)
				if execution.DeadlineAt == nil || execution.State.Terminal() {
					t.Fatalf("unexpected timed-out observation: %+v", execution)
				}
				// Admission precedes the recorded deadline; bound collection itself.
				settled := execution.DeadlineAt.Add(10 * time.Second)
				if finished.Before(settled) || finished.After(settled.Add(remoteAwaitReportGrace+time.Second)) {
					t.Fatalf("%s --wait did not respect its deadline, settle window, and reporting grace: elapsed=%s deadline=%s finished=%s", command, elapsed, execution.DeadlineAt, finished)
				}
				if source != "" && (len(execution.Supersedes) != 1 || execution.Supersedes[0].String() != source) {
					t.Fatal("continuation lost its local source")
				}
				journal, err := store.Open(f.journal, store.Options{ReadOnly: true})
				if err != nil {
					t.Fatal(err)
				}
				_, ackErr := journal.GetAcknowledgement(context.Background(), execution.ID)
				journal.Close()
				if !errors.Is(ackErr, store.ErrNotFound) {
					t.Fatal("stalled collection acknowledged an undelivered result", ackErr)
				}
			})
		}
	}
}

func TestRemoteRequestStagingCommands(t *testing.T) {
	for _, mode := range []string{"launch", "failure", "plan"} {
		t.Run(mode, func(t *testing.T) {
			f := newRemoteFixture(t)
			target := filepath.Join(f.root, "keep-me")
			if err := os.WriteFile(target, []byte("unchanged"), 0600); err != nil {
				t.Fatal(err)
			}
			oldName := "agentctl-delegate-" + strings.TrimPrefix(sha256Digest(mustRead(t, f.request)), "sha256:")[:16] + ".json"
			if err := os.Symlink(target, filepath.Join(f.root, oldName)); err != nil {
				t.Fatal(err)
			}
			var flags []string
			if mode == "plan" {
				flags = []string{"--plan"}
			}
			code, out := f.invoke("task", flags...)
			if code != 0 || (mode == "plan" && !strings.Contains(out, `"request_staged":true`)) {
				t.Fatalf("%d %s", code, out)
			}
			dir := filepath.Dir(f.stagedRequest(t))
			for name, want := range map[string]os.FileMode{dir: 0700, filepath.Join(dir, "request.json"): 0600} {
				info, err := os.Stat(name)
				if err != nil || info.Mode().Perm() != want {
					t.Fatalf("staging permissions: %s info=%v err=%v", name, info, err)
				}
			}
			if string(mustRead(t, target)) != "unchanged" {
				t.Fatal("staging followed the predictable symlink")
			}
			// Run the actual generated launch wrapper against a harmless CLI stub.
			bin := t.TempDir()
			script := "#!/bin/sh\ncat > /dev/null\ncat " + shellQuote(filepath.Join(f.root, "receipt")) + "\n"
			wantExit := 0
			if mode == "failure" {
				wantExit = 11
				script += "exit 11\n"
			}
			if err := os.WriteFile(filepath.Join(bin, "agentctl"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "/bin/sh", "-c", string(mustRead(t, filepath.Join(f.root, "launch-command"))))
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			cmd.Stdin = strings.NewReader("task")
			body, err := cmd.CombinedOutput()
			gotExit := 0
			if err != nil {
				var exit *exec.ExitError
				if !errors.As(err, &exit) {
					t.Fatal(err)
				}
				gotExit = exit.ExitCode()
			}
			if gotExit != wantExit {
				t.Fatalf("exit=%d want=%d output=%s", gotExit, wantExit, body)
			}
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("launch left its staging directory", err)
			}
		})
	}
}

func TestRemoteReviewReplayCollectsAfterDeadline(t *testing.T) {
	f := newRemoteFixture(t)
	f.selectRequest(t, `{"harness":"opencode","model":"provider/test-model","host":"remote"}`)
	deadline := time.Now().Add(-time.Minute)
	receipt := map[string]any{
		"id": remoteTestID, "origin_host_id": remoteTestHost, "state": "running", "deadline_at": deadline,
		"resolved":   model.DelegationTarget{Harness: "opencode", Model: "provider/test-model", Authority: model.AuthorityNative},
		"provenance": map[string]any{"configuration_sha256": "sha256:" + strings.Repeat("b", 64)},
	}
	f.writeJSON(t, "receipt", receipt)
	code, out := f.invoke("task", "--label", "review")
	if code != 0 {
		t.Fatal(out)
	}
	id := remoteLocalID(t, out)
	if f.execution(t, id).State.Terminal() {
		t.Fatal("detached review already collected")
	}
	receipt["state"] = "completed"
	f.writeJSON(t, "receipt", receipt)
	f.writeOutcomeFor(t, model.StateCompleted, "opencode")
	code, out = f.invoke("task", "--label", "review", "--wait", "--content")
	if code != 0 || out != "remote verified answer\n" {
		t.Fatalf("replay: %d %s", code, out)
	}
	row := f.execution(t, id)
	if row.State != model.StateCompleted || row.DeadlineAt == nil || !row.DeadlineAt.Equal(deadline) {
		t.Fatalf("unexpected collected state %s or deadline %v", row.State, row.DeadlineAt)
	}
	if !strings.Contains(string(mustRead(t, filepath.Join(f.root, "ssh-argv"))), "'await' '"+remoteTestID+"' '--output' 'json' '--explain' '--timeout'") {
		t.Fatal("expected a bounded remote await")
	}
}

func TestRemoteWaitReplayAfterDeadlineUsesCollectedOutcome(t *testing.T) {
	for _, command := range []string{"delegate", "continue"} {
		t.Run(command, func(t *testing.T) {
			f := newRemoteFixture(t)
			code, out := f.invoke("task", "--timeout", "1s", "--wait")
			if code != 0 {
				t.Fatal(out)
			}
			local := remoteLocalID(t, out)
			args := []string{"delegate", "--cwd", f.root, "--request-file", f.request, "--prompt-stdin", "--timeout", "1s", "--wait"}
			if command == "continue" {
				args = []string{"continue", local, "--request-key", "collected-next", "--prompt-stdin", "--timeout", "1s", "--wait"}
				for _, name := range []string{"terminal", "result"} {
					p := filepath.Join(f.root, name)
					if err := os.WriteFile(p, []byte(strings.ReplaceAll(string(mustRead(t, p)), remoteTestID, remoteNextID)), 0600); err != nil {
						t.Fatal(err)
					}
				}
				code, out = f.command("task", args...)
				if code != 0 {
					t.Fatal(out)
				}
				local = remoteLocalID(t, out)
			}
			execution := f.execution(t, local)
			past := time.Now().Add(-time.Minute)
			execution.DeadlineAt = &past
			journal, err := store.Open(f.journal, store.Options{})
			if err != nil {
				t.Fatal(err)
			}
			_, err = journal.UpdateExecution(context.Background(), execution, execution.Revision)
			journal.Close()
			if err != nil {
				t.Fatal(err)
			}
			called := filepath.Join(f.root, "unexpected-ssh")
			script := "#!/bin/sh\necho called > " + shellQuote(called) + "\nexit 255\n"
			if err := os.WriteFile(filepath.Join(f.root, "fake-ssh"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			code, out = f.command("task", append(args, "--content")...)
			if code != 0 || out != "remote verified answer\n" {
				t.Fatalf("replay: %d %s", code, out)
			}
			if _, err := os.Stat(called); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("collected replay contacted SSH", err)
			}
		})
	}
}

func TestRemoteBusyBudgetForwarded(t *testing.T) {
	for _, budget := range []string{"300s", "0"} {
		t.Run(budget, func(t *testing.T) {
			f := newRemoteFixture(t)
			code, out := f.invoke("task", "--timeout", "40m", "--journal-busy-budget", budget, "--label", "noise.test")
			if code != 0 {
				t.Fatalf("%d %s", code, out)
			}
			command := string(mustRead(t, filepath.Join(f.root, "launch-command")))
			duration, _ := time.ParseDuration(budget)
			if !strings.Contains(command, remoteCommand("--journal-busy-budget", duration.String())) {
				t.Fatalf("budget dropped: %s", command)
			}
		})
	}
}

func TestAwaitAnyRemotePrefix(t *testing.T) {
	f := newRemoteFixture(t)
	code, out := f.invoke("task", "--label", "noise.remote")
	if code != 0 {
		t.Fatal(out)
	}
	id := remoteLocalID(t, out)
	code, out = f.command("", "await-any", "--label-prefix", "noise.", "--timeout", "200ms")
	if code != 0 || !strings.Contains(out, `"execution_id":"`+id+`"`) {
		t.Fatalf("remote terminal invisible: %d %s", code, out)
	}
	e := f.execution(t, id)
	if e.State != model.StateCompleted {
		t.Fatalf("terminal not collected: %+v", e)
	}
	j, err := store.Open(f.journal, store.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	parsed, _ := ids.ParseExecutionID(id)
	_, err = j.GetAcknowledgement(context.Background(), parsed)
	j.Close()
	if err != nil {
		t.Fatalf("winner not acknowledged: %v", err)
	}
	code, out = f.command("", "await-any", "--label-prefix", "noise.", "--timeout", "10ms")
	if code != 9 {
		t.Fatalf("acknowledged terminal repeated: %d %s", code, out)
	}
}

func TestAwaitAnyRemoteFailureAndNoAcknowledge(t *testing.T) {
	for _, state := range []model.State{model.StateCompleted, model.StateFailed, model.StateCancelled, model.StateOrphaned} {
		t.Run(string(state), func(t *testing.T) {
			f := newRemoteFixture(t)
			code, out := f.invoke("task", "--label", "noise.remote")
			if code != 0 {
				t.Fatal(out)
			}
			id := remoteLocalID(t, out)
			at := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
			f.writeJSON(t, "terminal", map[string]any{"id": remoteTestID, "origin_host_id": remoteTestHost, "state": state, "terminal_at": at, "updated_at": at, "liveness": "exited"})
			f.writeOutcome(t, state)
			code, out = f.command("", "await-any", "--execution", id, "--timeout", "1s", "--no-acknowledge")
			want := map[model.State]int{model.StateCompleted: 0, model.StateFailed: 11, model.StateCancelled: 12, model.StateOrphaned: 13}[state]
			if code != want || !strings.Contains(out, `"acknowledged":false`) || !strings.Contains(out, `"trigger_at":"2026-11-08T00:00:00Z"`) {
				t.Fatalf("%d %s", code, out)
			}
			e := f.execution(t, id)
			if e.State != state || e.TerminalAt == nil || !e.TerminalAt.Equal(at) {
				t.Fatalf("terminal time/state lost: %+v", e)
			}
			j, err := store.Open(f.journal, store.Options{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			parsed, _ := ids.ParseExecutionID(id)
			_, ackErr := j.GetAcknowledgement(context.Background(), parsed)
			_, outcomeErr := j.GetOutcome(context.Background(), parsed)
			j.Close()
			if !errors.Is(ackErr, store.ErrNotFound) || outcomeErr != nil {
				t.Fatalf("ack=%v outcome=%v", ackErr, outcomeErr)
			}
			// Advancing --since must work against the cached terminal too.
			code, out = f.command("", "await-any", "--execution", id, "--since", at.Format(time.RFC3339Nano), "--timeout", "10ms")
			if code != 9 {
				t.Fatalf("terminal repeated after since: %d %s", code, out)
			}
		})
	}
}

func TestAwaitAnyRemoteStalledStatusReleasesJournal(t *testing.T) {
	f := newRemoteFixture(t)
	code, out := f.invoke("task", "--label", "noise.remote")
	if code != 0 {
		t.Fatal(out)
	}
	script := string(mustRead(t, filepath.Join(f.root, "fake-ssh")))
	// No descendants: cancellation reaps the SSH fixture itself.
	script = strings.Replace(script, "*\"'status'\"*) cat terminal", `*"'status'"*) touch probing; exec sleep 10`, 1)
	if err := os.WriteFile(filepath.Join(f.root, "fake-ssh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var waitCode int
	var waitOut string
	go func() {
		defer close(done)
		waitCode, waitOut = f.command("", "await-any", "--label-prefix", "noise.", "--timeout", "300ms")
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(f.root, "probing")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("SSH not started")
		}
		time.Sleep(time.Millisecond)
	}
	j, err := store.Open(f.journal, store.Options{LockTimeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("SSH holds journal: %v", err)
	}
	j.Close()
	<-done
	if waitCode != 9 || !strings.Contains(waitOut, `"timeout"`) {
		t.Fatalf("%d %s", waitCode, waitOut)
	}
}

func TestAwaitAnyRemoteCollectsOnlyWinner(t *testing.T) {
	f := newRemoteFixture(t)
	code, out := f.invoke("first", "--label", "noise.remote")
	if code != 0 {
		t.Fatal(out)
	}
	first := remoteLocalID(t, out)
	f.writeJSON(t, "receipt", map[string]any{"id": remoteNextID, "origin_host_id": remoteTestHost, "state": "running", "resolved": model.DelegationTarget{Harness: "cursor", Model: "remote-only-model", Host: "other-workstation", Authority: model.AuthorityNative}, "provenance": map[string]any{"configuration_sha256": "sha256:" + strings.Repeat("b", 64)}})
	body := strings.Replace(string(mustRead(t, f.request)), "test-work-1", "test-work-2", 1)
	if err := os.WriteFile(f.request, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	code, out = f.invoke("second", "--label", "noise.remote")
	if code != 0 {
		t.Fatal(out)
	}
	second := remoteLocalID(t, out)
	at := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	for _, item := range []struct {
		name, id string
		at       time.Time
	}{{"terminal", remoteTestID, at}, {"terminal-next", remoteNextID, at.Add(time.Minute)}} {
		f.writeJSON(t, item.name, map[string]any{"id": item.id, "origin_host_id": remoteTestHost, "state": "completed", "updated_at": item.at, "terminal_at": item.at})
	}
	if err := os.WriteFile(filepath.Join(f.root, "result-next"), bytes.ReplaceAll(mustRead(t, filepath.Join(f.root, "result")), []byte(remoteTestID), []byte(remoteNextID)), 0600); err != nil {
		t.Fatal(err)
	}
	script := string(mustRead(t, filepath.Join(f.root, "fake-ssh")))
	for _, command := range []string{"await", "status", "result"} {
		file := "terminal"
		if command == "result" {
			file = "result"
		}
		script = strings.Replace(script, "*\"'"+command+"'\"*) cat "+file, "*\"'"+command+"'\"*) case \"$3\" in *"+remoteNextID+"*) cat "+file+"-next ;; *) cat "+file+" ;; esac", 1)
	}
	if err := os.WriteFile(filepath.Join(f.root, "fake-ssh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	code, out = f.command("", "await-any", "--label-prefix", "noise.", "--timeout", "2s")
	if code != 0 || !strings.Contains(out, `"execution_id":"`+first+`"`) || !strings.Contains(out, `"pending_matches":1`) {
		t.Fatalf("%d %s", code, out)
	}
	if e := f.execution(t, second); e.State != model.StateRunning {
		t.Fatalf("loser collected: %+v", e)
	}
	calls := string(mustRead(t, filepath.Join(f.root, "ssh-argv")))
	if strings.Count(calls, "'result'") != 1 || strings.Contains(calls, "'result' '"+remoteNextID+"'") {
		t.Fatalf("losing remote was collected: %s", calls)
	}
	code, out = f.command("", "await-any", "--label-prefix", "noise.", "--timeout", "2s")
	if code != 0 || !strings.Contains(out, `"execution_id":"`+second+`"`) {
		t.Fatalf("second never drained: %d %s", code, out)
	}
}

func TestAwaitAnyRemoteAttentionAndIdentity(t *testing.T) {
	f := newRemoteFixture(t)
	code, out := f.invoke("task", "--label", "noise.remote")
	if code != 0 {
		t.Fatal(out)
	}
	id := remoteLocalID(t, out)
	f.writeJSON(t, "terminal", map[string]any{"id": remoteTestID, "origin_host_id": remoteTestHost, "state": "attention", "updated_at": "2026-11-08T00:00:00Z"})
	code, out = f.command("", "await-any", "--label-prefix", "noise.", "--timeout", "1s")
	if code != 10 || !strings.Contains(out, `"execution_id":"`+id+`"`) || !strings.Contains(out, `"matched_kind":"attention"`) {
		t.Fatalf("%d %s", code, out)
	}
	if e := f.execution(t, id); e.State != model.StateRunning {
		t.Fatalf("attention collection mutated local row: %+v", e)
	}
	f.writeJSON(t, "terminal", map[string]any{"id": remoteNextID, "origin_host_id": remoteTestHost, "state": "completed"})
	code, out = f.command("", "await-any", "--label-prefix", "noise.", "--timeout", "1s")
	if code != 11 || !strings.Contains(out, "delegate_remote_receipt_invalid") || !strings.Contains(out, `"execution_id":"`+id+`"`) || !strings.Contains(out, `"await","`+id+`"`) {
		t.Fatalf("identity mismatch not actionable: %d %s", code, out)
	}
}

func TestAwaitAnyRemoteOpenCodeCapacityPauseOffersRecovery(t *testing.T) {
	f := newRemoteFixture(t)
	f.selectRequest(t, `{"harness":"opencode","model":"provider/test-model","host":"remote"}`)
	f.writeJSON(t, "receipt", map[string]any{
		"id": remoteTestID, "origin_host_id": remoteTestHost, "state": "running",
		"resolved":   model.DelegationTarget{Harness: "opencode", Model: "provider/test-model", Authority: model.AuthorityNative},
		"provenance": map[string]any{"configuration_sha256": "sha256:" + strings.Repeat("b", 64)},
	})
	code, out := f.invoke("task")
	if code != 0 {
		t.Fatal(out)
	}
	id := remoteLocalID(t, out)
	rateLimit := &model.NativeRateLimit{Attempt: 2, HTTPStatus: 429, RetryAfterMS: 7200000, ProviderErrorType: "provider.rate-limit"}
	receipt := map[string]any{
		"id": remoteTestID, "origin_host_id": remoteTestHost, "state": "attention", "liveness": "blocked",
		"source_state": "paused_capacity", "rate_limit": rateLimit, "updated_at": "2026-11-08T00:00:00Z",
		"observation": model.Observation{Source: model.ObservationNativeStream, Integrity: model.IntegrityVerified, ObservedAt: time.Now()},
	}
	f.writeJSON(t, "terminal", receipt)
	code, out = f.command("", "await-any", "--execution", id, "--timeout", "2s")
	if code != 10 || !strings.Contains(out, `"recovery_state":"paused_capacity"`) ||
		!strings.Contains(out, `"retry_after_ms":7200000`) || !strings.Contains(out, failureMessageOpenCodeRateLimit) ||
		!strings.Contains(out, `"continue","`+id+`"`) || !strings.Contains(out, `"status","`+id+`"`) ||
		strings.Contains(out, "--ignore-attention") || strings.Contains(out, `"events","`) || strings.Contains(out, `"cancel","`) {
		t.Fatalf("remote park exit=%d: %s", code, out)
	}
	if e := f.execution(t, id); e.State != model.StateRunning || e.RateLimit != nil {
		t.Fatalf("remote status changed the local journal: %+v", e)
	}
	rateLimit.ProviderErrorType = "unsafe provider text"
	f.writeJSON(t, "terminal", receipt)
	code, out = f.command("", "status", id)
	if code == 0 || !strings.Contains(out, "delegate_remote_receipt_invalid") || strings.Contains(out, rateLimit.ProviderErrorType) {
		t.Fatalf("invalid provider metadata exit=%d: %s", code, out)
	}
	t.Run("direct_await", func(t *testing.T) {
		remoteError := output.NewError(output.CodeAttentionRequired, "execution requires attention", true).
			WithDetail("recovery_state", "paused_capacity").
			WithActions(output.NextAction{Label: "Read parked failure events", Argv: []string{"agentctl", "events", remoteNextID}})
		body, err := json.Marshal(output.ErrorDocument{SchemaVersion: 1, Error: remoteError})
		if err != nil {
			t.Fatal(err)
		}
		for name, value := range map[string]string{"fail": "10", "diagnostic": "", "fail-output": string(body)} {
			if err := os.WriteFile(filepath.Join(f.root, name), []byte(value), 0600); err != nil {
				t.Fatal(err)
			}
		}
		code, out := f.command("", "await", id, "--timeout", "2s")
		if code != 10 || !strings.Contains(out, `"status","`+id+`"`) || !strings.Contains(out, `"continue","`+id+`"`) ||
			strings.Contains(out, `"events","`) {
			t.Fatalf("remote await exit=%d: %s", code, out)
		}
	})
}

func cloneRemoteCandidate(t *testing.T, f remoteFixture, source, destination string) string {
	t.Helper()
	e := f.execution(t, source)
	e.ID = ids.ExecutionID("")
	e.Delegation.RemotePlan.SSHDestination = destination
	if destination == "unreachable" {
		e.Delegation.RemotePlan.Host = "unreachable-workstation"
		e.Delegation.Resolved.Host = "unreachable-workstation"
	}
	j, err := store.Open(f.journal, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	created, _, err := j.CreateExecution(context.Background(), e, contracts.MutationKey{})
	if err != nil {
		t.Fatal(err)
	}
	return created.ID.String()
}

func TestAwaitAnyRemoteWinnerSurvivesProbeErrors(t *testing.T) {
	for _, failedFirst := range []bool{false, true} {
		t.Run(fmt.Sprint(failedFirst), func(t *testing.T) {
			f := newRemoteFixture(t)
			code, out := f.invoke("winner", "--label", "noise.remote")
			if code != 0 {
				t.Fatal(out)
			}
			winner := remoteLocalID(t, out)
			failed := cloneRemoteCandidate(t, f, winner, "unreachable")
			script := string(mustRead(t, filepath.Join(f.root, "fake-ssh")))
			script = strings.Replace(script, "case \"$3\" in", "if [ \"$2\" = unreachable ]; then exit 255; fi\ncase \"$3\" in", 1)
			if err := os.WriteFile(filepath.Join(f.root, "fake-ssh"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			first, second := winner, failed
			if failedFirst {
				first, second = failed, winner
			}
			code, out = f.command("", "await-any", "--execution", first, "--execution", second, "--timeout", "1s")
			var doc struct {
				Result struct {
					ExecutionID string `json:"execution_id"`
				} `json:"result"`
				Warnings []output.Warning `json:"warnings"`
			}
			if err := json.Unmarshal([]byte(out), &doc); err != nil {
				t.Fatal(err)
			}
			if code != 0 || doc.Result.ExecutionID != winner || len(doc.Warnings) != 1 || doc.Warnings[0].Details["execution_id"] != failed {
				t.Fatalf("winner hidden by unreachable host: %d %s", code, out)
			}
			if e := f.execution(t, failed); e.State != model.StateRunning {
				t.Fatalf("failed probe changed row: %+v", e)
			}
		})
	}
}

func TestAwaitAnyRemoteProbeErrorWaitsForDeadline(t *testing.T) {
	f := newRemoteFixture(t)
	code, out := f.invoke("task", "--label", "noise.remote")
	if code != 0 {
		t.Fatal(out)
	}
	cloneRemoteCandidate(t, f, remoteLocalID(t, out), "unreachable")
	if err := os.WriteFile(filepath.Join(f.root, "fail"), []byte("255"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"diagnostic", "fail-output"} {
		if err := os.WriteFile(filepath.Join(f.root, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now()
	code, out = f.command("", "await-any", "--label-prefix", "noise.", "--timeout", "200ms")
	if code != 11 || !strings.Contains(out, `"remote_failure"`) || time.Since(start) < 180*time.Millisecond {
		t.Fatalf("probe error returned before deadline: %s %d %s", time.Since(start), code, out)
	}
	var doc struct {
		Warnings []output.Warning `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil || len(doc.Warnings) != 2 {
		t.Fatalf("missing per-host errors: %v %s", err, out)
	}
}

func TestAwaitAnyRemoteProbeErrorRecoversWithoutTimeout(t *testing.T) {
	f := newRemoteFixture(t)
	code, out := f.invoke("task", "--label", "noise.remote")
	if code != 0 {
		t.Fatal(out)
	}
	script := string(mustRead(t, filepath.Join(f.root, "fake-ssh")))
	script = strings.Replace(script, `*"'status'"*) cat terminal`, `*"'status'"*) if [ ! -f retried ]; then touch retried; exit 255; fi; cat terminal`, 1)
	if err := os.WriteFile(filepath.Join(f.root, "fake-ssh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	code, out = f.command("", "await-any", "--label-prefix", "noise.", "--no-timeout")
	if code != 0 || strings.Contains(out, "await_any_remote_probe_failed") {
		t.Fatalf("transient probe error did not recover: %d %s", code, out)
	}
}

func TestAwaitAnyLabelPrefixCandidateLimit(t *testing.T) {
	f := newRemoteFixture(t)
	code, out := f.invoke("task", "--label", "noise.remote")
	if code != 0 {
		t.Fatal(out)
	}
	source := remoteLocalID(t, out)
	for range awaitAnyMaxExecutions {
		cloneRemoteCandidate(t, f, source, "operator@ssh-alias")
	}
	code, out = f.command("", "await-any", "--label-prefix", "noise.", "--timeout", "200ms")
	if code != 2 || !strings.Contains(out, `"candidate_limit":256`) {
		t.Fatalf("prefix candidate set not bounded: %d %s", code, out)
	}
	if calls := string(mustRead(t, filepath.Join(f.root, "ssh-argv"))); strings.Contains(calls, "'status'") {
		t.Fatal("oversized selector started SSH probes")
	}
}

func TestAwaitAnyRemoteIntegrityIsActionableForEitherKind(t *testing.T) {
	for _, initial := range []string{"running", "completed"} {
		t.Run(initial, func(t *testing.T) {
			f := newRemoteFixture(t)
			var receipt map[string]any
			if err := json.Unmarshal(mustRead(t, filepath.Join(f.root, "receipt")), &receipt); err != nil {
				t.Fatal(err)
			}
			receipt["result"].(map[string]any)["state"] = initial
			body, _ := json.Marshal(receipt)
			if err := os.WriteFile(filepath.Join(f.root, "receipt"), body, 0600); err != nil {
				t.Fatal(err)
			}
			code, out := f.invoke("task", "--label", "noise.remote")
			if code != 0 {
				t.Fatal(out)
			}
			id := remoteLocalID(t, out)
			f.writeJSON(t, "terminal", map[string]any{"id": remoteTestID, "origin_host_id": remoteTestHost, "state": "completed", "updated_at": "2026-11-08T00:00:00Z", "observation": map[string]any{"source": "status_api", "integrity": "conflicted", "observed_at": "2026-11-08T00:00:00Z"}})
			for _, kind := range []string{"terminal", "attention"} {
				code, out = f.command("", "await-any", "--execution", id, "--kinds", kind, "--timeout", "100ms")
				if code != 13 || !strings.Contains(out, `"matched_kind":"integrity"`) {
					t.Fatalf("%s: %d %s", kind, code, out)
				}
			}
		})
	}
}

func TestAwaitAnyRemoteClockSkewRemainsUnreconciled(t *testing.T) {
	f := newRemoteFixture(t)
	code, out := f.invoke("task", "--label", "noise.remote")
	if code != 0 {
		t.Fatal(out)
	}
	id := remoteLocalID(t, out)
	at := time.Now().UTC().Add(-time.Hour)
	f.writeJSON(t, "terminal", map[string]any{"id": remoteTestID, "origin_host_id": remoteTestHost, "state": "completed", "updated_at": at, "terminal_at": at})
	for i := 0; i < 2; i++ {
		code, out = f.command("", "await-any", "--label-prefix", "noise.", "--no-acknowledge", "--timeout", "100ms")
		if code != 0 || !strings.Contains(out, `"execution_id":"`+id+`"`) {
			t.Fatalf("round %d: %d %s", i, code, out)
		}
	}
	code, out = f.command("", "recent", "--unreconciled")
	if code != 0 || !strings.Contains(out, id) {
		t.Fatalf("uncollected result hidden: %d %s", code, out)
	}
}

func TestAwaitAnyRemoteConflictAfterSince(t *testing.T) {
	f := newRemoteFixture(t)
	code, out := f.invoke("task", "--label", "noise.remote")
	if code != 0 {
		t.Fatal(out)
	}
	id := remoteLocalID(t, out)
	f.writeJSON(t, "terminal", map[string]any{"id": remoteTestID, "origin_host_id": remoteTestHost, "state": "completed", "updated_at": "2026-11-08T10:00:00Z", "terminal_at": "2026-11-08T10:00:00Z", "observation": map[string]any{"source": "status_api", "integrity": "conflicted", "observed_at": "2026-11-08T11:00:00Z"}})
	for _, kind := range []string{"terminal", "attention"} {
		code, out = f.command("", "await-any", "--execution", id, "--kinds", kind, "--since", "2026-11-08T10:30:00Z", "--timeout", "100ms")
		if code != 13 || !strings.Contains(out, `"trigger_at":"2026-11-08T11:00:00Z"`) || !strings.Contains(out, `"matched_kind":"integrity"`) {
			t.Fatalf("new remote conflict hidden by since (%s): %d %s", kind, code, out)
		}
	}
	code, out = f.command("", "await-any", "--execution", id, "--since", "2026-11-08T11:00:00Z", "--timeout", "100ms")
	if code != 9 {
		t.Fatalf("conflict repeated after resume: %d %s", code, out)
	}
}

func TestAwaitAnyRemoteCollectionHonorsCancellation(t *testing.T) {
	f := newRemoteFixture(t)
	code, out := f.invoke("task", "--label", "noise.remote")
	if code != 0 {
		t.Fatal(out)
	}
	id := remoteLocalID(t, out)
	script := string(mustRead(t, filepath.Join(f.root, "fake-ssh")))
	script = strings.Replace(script, `*"'await'"*) cat terminal`, `*"'await'"*) touch collecting; exec sleep 10`, 1)
	if err := os.WriteFile(filepath.Join(f.root, "fake-ssh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	done := make(chan int, 1)
	go func() {
		done <- a.run(ctx, []string{"--config", f.config, "--journal", f.journal, "await-any", "--execution", id, "--timeout", "100ms"})
	}()
	for {
		if _, err := os.Stat(filepath.Join(f.root, "collecting")); err == nil {
			break
		}
		if ctx.Err() != nil {
			<-done
			t.Fatal("remote collection did not start")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case code := <-done:
		if code != 12 {
			t.Fatalf("cancellation: %d %s", code, stdout.String())
		}
	case <-time.After(2 * time.Second):
		<-done
		t.Fatal("collection ignored parent cancellation")
	}
}

func TestAwaitAnyJournalTimeoutOverridesOldProbeError(t *testing.T) {
	f := newRemoteFixture(t)
	code, out := f.invoke("task", "--label", "noise.remote")
	if code != 0 {
		t.Fatal(out)
	}
	script := string(mustRead(t, filepath.Join(f.root, "fake-ssh")))
	script = strings.Replace(script, `*"'status'"*) cat terminal`, `*"'status'"*) touch probed; exit 255`, 1)
	if err := os.WriteFile(filepath.Join(f.root, "fake-ssh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var waitCode int
	var waitOut string
	go func() {
		defer close(done)
		waitCode, waitOut = f.command("", "await-any", "--label-prefix", "noise.", "--timeout", "800ms", "--journal-busy-budget", "2s")
	}()
	until := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(f.root, "probed")); err == nil {
			break
		}
		if time.Now().After(until) {
			<-done
			t.Fatal("remote probe did not run")
		}
		time.Sleep(time.Millisecond)
	}
	holder, err := store.Open(f.journal, store.Options{LockTimeout: time.Second})
	if err != nil {
		<-done
		t.Fatal(err)
	}
	defer holder.Close()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		holder.Close()
		<-done
		t.Fatal("journal contention exceeded wait deadline")
	}
	if waitCode != 9 || !strings.Contains(waitOut, "while the journal was busy") || strings.Contains(waitOut, "await_any_remote_probe_failed") {
		t.Fatalf("old probe error masked current journal timeout: %d %s", waitCode, waitOut)
	}
}

// The fake SSH transport executes the destination's delegate command using
// this test executable as agentctl, with its own profile and journal.
func TestSSHDelegateReceiver(t *testing.T) {
	if os.Getenv("AGENTCTL_TEST_SSH_RECEIVER") == "" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			var stdout, stderr bytes.Buffer
			a := testApp(&stdout, &stderr)
			a.stdin = os.Stdin
			args := []string{"--config", os.Getenv("AGENTCTL_TEST_SSH_CONFIG"), "--journal", os.Getenv("AGENTCTL_TEST_SSH_JOURNAL")}
			code := a.run(context.Background(), append(args, os.Args[i+1:]...))
			_, _ = stdout.WriteTo(os.Stdout)
			_, _ = stderr.WriteTo(os.Stderr)
			_ = os.RemoveAll(os.Getenv("AGENTCTL_STATE_HOME"))
			os.Exit(code)
		}
	}
	t.Fatal("missing destination CLI arguments")
}

func TestSSHDelegateForwardsCloudPoolPlans(t *testing.T) {
	for _, harness := range []string{"cursor-cloud", "codex-cloud"} {
		t.Run(harness, func(t *testing.T) {
			sender := newRemoteFixture(t)
			receiver := cloudFixture(t, harness, "git@github.com:owner/project", "exit 5", true)
			cfg, err := config.Load(receiver.config)
			if err != nil {
				t.Fatal(err)
			}
			profile := cfg.Profiles["test"]
			profile.Route = &config.Route{ThisHost: "other-workstation", Hosts: map[string]string{"remote": "other-workstation"}}
			cfg.Profiles["test"] = profile
			if err := config.Save(receiver.config, cfg, true); err != nil {
				t.Fatal(err)
			}
			t.Setenv("AGENTCTL_TEST_SSH_RECEIVER", "1")
			t.Setenv("AGENTCTL_TEST_SSH_CONFIG", receiver.config)
			t.Setenv("AGENTCTL_TEST_SSH_JOURNAL", receiver.journal)
			binary, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			shim := "#!/bin/sh\ntee -a " + shellQuote(filepath.Join(sender.root, "received-prompts")) +
				" | " + shellQuote(binary) + " -test.run '^TestSSHDelegateReceiver$' -- \"$@\"\n"
			if err := os.WriteFile(filepath.Join(sender.root, "agentctl"), []byte(shim), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", sender.root+string(os.PathListSeparator)+os.Getenv("PATH"))
			ssh := "#!/bin/sh\nwhile [ \"$1\" = -o ]; do shift 2; done\nTMPDIR=" + shellQuote(sender.root) + " exec /bin/sh -c \"$3\"\n"
			if err := os.WriteFile(os.Getenv("AGENTCTL_SSH"), []byte(ssh), 0700); err != nil {
				t.Fatal(err)
			}
			// Both cloud harnesses return the cloud run's answer, so an SSH
			// route forwards them; the remote host resolves the checkout.
			for _, args := range [][]string{{"init", "--quiet", "-b", "fixture/main"}, {"remote", "add", "origin", "git@github.com:owner/project"}} {
				if out, err := exec.Command("git", append([]string{"-C", sender.root}, args...)...).CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v %s", args, err, out)
				}
			}
			sender.selectRequest(t, `{"pool":"cloud","host":"remote"}`)
			code, out := sender.invoke("valid plan prompt", "--plan")
			if code != 0 || !strings.Contains(out, `"harness":"`+harness+`"`) {
				t.Fatalf("allowed pool plan: %d %s", code, out)
			}
			if staged, err := filepath.Glob(filepath.Join(sender.root, "agentctl-delegate.*")); err != nil || len(staged) != 0 {
				t.Fatalf("staged requests remain: %v, %v", staged, err)
			}

		})
	}
}

func TestRemoteInlineRequestStagedAcrossPlanLaunchAndReplay(t *testing.T) {
	f := newRemoteFixture(t)
	const body = `{"schema_version":1,"request_key":"inline ' $(false) key","selector":{"pool":"implement","host":"remote"}}`
	args := []string{"delegate", "--cwd", f.root, "--request-json", body, "--prompt-stdin"}
	code, out := f.command("private task", append(args, "--plan")...)
	if code != 0 || !strings.Contains(out, `"request_staged":true`) || string(mustRead(t, f.stagedRequest(t))) != body {
		t.Fatalf("plan %d %s", code, out)
	}
	code, out = f.command("private task", args...)
	if code != 0 {
		t.Fatal(out)
	}
	id := remoteLocalID(t, out)
	code, out = f.command("private task", args...)
	if code != 0 || remoteLocalID(t, out) != id || !strings.Contains(out, `"reused":true`) {
		t.Fatalf("replay %d %s", code, out)
	}
	argv := string(mustRead(t, filepath.Join(f.root, "ssh-argv")))
	if strings.Contains(argv, "request-json") || strings.Contains(argv, "request_key") || strings.Contains(argv, "$(false)") || strings.Contains(argv, "private task") || !strings.Contains(argv, "--ssh-check-route") || !strings.Contains(argv, "--request-file") {
		t.Fatalf("unexpected SSH commands: %s", argv)
	}
	staged, err := filepath.Glob(filepath.Join(f.root, "agentctl-delegate.*", "request.json"))
	if err != nil || len(staged) != 3 {
		t.Fatalf("staged requests: %v %v", staged, err)
	}
	for _, path := range staged {
		if string(mustRead(t, path)) != body {
			t.Fatalf("request changed: %s", path)
		}
	}
}

func TestRemoteCodexPlanReplaysReportedHandoffOffline(t *testing.T) {
	for _, contract := range []string{"default", "none", ""} {
		t.Run("contract-"+contract, func(t *testing.T) {
			f := newRemoteFixture(t)
			f.selectRequest(t, `{"host":"remote","harness":"codex-cloud","model":"remote-only-model"}`)
			var doc struct{ Result map[string]any }
			if err := json.Unmarshal(mustRead(t, filepath.Join(f.root, "receipt")), &doc); err != nil {
				t.Fatal(err)
			}
			doc.Result["resolved"].(map[string]any)["harness"] = "codex-cloud"
			if contract != "" {
				doc.Result["handoff_contract"] = contract
			}
			f.writeJSON(t, "receipt", doc.Result)
			if code, out := f.invoke("task"); code != 0 {
				t.Fatal(out)
			}
			t.Setenv("AGENTCTL_SSH", filepath.Join(f.root, "missing-ssh"))
			code, plan := f.invoke("task", "--plan")
			if code != 0 || !strings.Contains(plan, `"reused":true`) || strings.Contains(plan, "handoff_footer") != (contract == "default") || strings.Contains(plan, "handoff_contract") != (contract != "") {
				t.Fatalf("replay %d %s", code, plan)
			}
			if contract == "default" {
				// A pre-upgrade receipt reported only the contract.
				legacy, _ := json.Marshal(codexCloudHandoffIntro + codexCloudHandoffSummary)
				if !strings.Contains(plan, `"handoff_footer":`+string(legacy)) {
					t.Fatalf("legacy footer changed: %s", plan)
				}
			}
			if contract != "" && (!strings.Contains(plan, `"handoff_contract":"`+contract+`"`) || !strings.Contains(plan, codexCloudCollection)) {
				t.Fatalf("missing reported contract: %s", plan)
			}
		})
	}
}

func TestRemoteReviewDeadline(t *testing.T) {
	for _, tc := range []struct {
		name     string
		reported bool
		args     []string
	}{
		{"default", true, nil},
		{"reported-preferred", true, []string{"--timeout", "1m"}},
		{"older-host", false, []string{"--timeout", "1m"}},
		{"older-host-without-timeout", false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRemoteFixture(t)
			f.selectRequest(t, `{"harness":"opencode","model":"provider/test-model","host":"remote"}`)
			receipt := map[string]any{
				"id": remoteTestID, "origin_host_id": remoteTestHost, "state": "running",
				"resolved":   model.DelegationTarget{Harness: "opencode", Model: "provider/test-model", Authority: model.AuthorityNative},
				"provenance": map[string]any{"configuration_sha256": "sha256:" + strings.Repeat("b", 64)},
			}
			start := time.Now()
			deadline := start.Add(reviewTimeout).UTC()
			if tc.reported || len(tc.args) != 0 {
				receipt["review_log"] = "/remote/review.jsonl"
			}
			if tc.reported {
				receipt["deadline_at"] = deadline
			}
			f.writeJSON(t, "receipt", receipt)
			f.writeOutcomeFor(t, model.StateCompleted, "opencode")
			code, out := f.invoke("fixture-prompt", append([]string{"--label", "review"}, tc.args...)...)
			if code != 0 {
				t.Fatal(out)
			}
			id := remoteLocalID(t, out)
			recorded := f.execution(t, id).DeadlineAt
			// Legacy hosts did not enforce a default review timeout.
			if !tc.reported && len(tc.args) == 0 {
				if recorded != nil || strings.Contains(out, `"deadline_at":`) {
					t.Fatalf("unexpected deadline %v", recorded)
				}
				code, out := f.command("", "await", id, "--through-execution-deadline")
				if code != output.ExitCodeFor(output.CodeCapabilityUnavailable) || !strings.Contains(out, "execution_deadline_unavailable") {
					t.Fatal(out)
				}
				return
			}
			if !strings.Contains(out, `"deadline_at":`) {
				t.Fatal(out)
			}
			if recorded == nil || tc.reported && !recorded.Equal(deadline) ||
				!tc.reported && (recorded.Before(start.Add(time.Minute)) || recorded.After(time.Now().Add(time.Minute))) {
				t.Fatalf("unexpected deadline %v", recorded)
			}
			if code, out := f.command("", "await", id, "--through-execution-deadline"); code != 0 {
				t.Fatal(out)
			}
		})
	}
}

func TestAwaitAnyRemoteReviewLog(t *testing.T) {
	f := newRemoteFixture(t)
	for name, path := range map[string]string{"receipt": "/remote/review-first.jsonl", "terminal": "/remote/review-last.jsonl"} {
		var doc struct{ Result map[string]any }
		if err := json.Unmarshal(mustRead(t, filepath.Join(f.root, name)), &doc); err != nil {
			t.Fatal(err)
		}
		doc.Result["review_log"] = path
		f.writeJSON(t, name, doc.Result)
	}
	code, out := f.invoke("fixture-prompt")
	if code != 0 || !strings.Contains(out, "/remote/review-first.jsonl") {
		t.Fatal("admission omitted review log")
	}
	id := remoteLocalID(t, out)
	code, out = f.command("", "await-any", "--execution", id, "--timeout", "5s")
	if code != 0 || !strings.Contains(out, "/remote/review-last.jsonl") || f.execution(t, id).ReviewLog != "/remote/review-last.jsonl" {
		t.Fatalf("remote collection exit %d", code)
	}
}

func TestMaintenanceCollectsRemoteOutcome(t *testing.T) {
	f := newRemoteFixture(t)
	code, out := f.invoke("task")
	if code != 0 {
		t.Fatal(out)
	}
	id := remoteLocalID(t, out)
	a := testApp(&bytes.Buffer{}, &bytes.Buffer{})
	c := common{configPath: f.config, journalPath: f.journal}
	m := journalMaintenance{}
	if err := m.run(context.Background(), a, c, f.journal); err != nil {
		t.Fatal(err)
	}
	e := f.execution(t, id)
	if e.State != model.StateCompleted {
		t.Fatalf("state=%s", e.State)
	}
	if _, err := os.Stat(filepath.Join(f.root, "source-ack")); !os.IsNotExist(err) {
		t.Error("maintenance acknowledged the source result")
	}
	if code, out := f.command("", "result", id, "--no-acknowledge"); code != 0 || !strings.Contains(out, "remote verified answer") {
		t.Fatalf("read without acknowledgement: %d %s", code, out)
	}
	j, err := store.Open(f.journal, store.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if _, err := j.GetOutcome(context.Background(), e.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := j.GetAcknowledgement(context.Background(), e.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("maintenance acknowledged result: %v", err)
	}
}

func TestRemoteCollectionWriteFailure(t *testing.T) {
	f := newRemoteFixture(t)
	code, out := f.invoke("task")
	if code != 0 {
		t.Fatal(out)
	}
	e := f.execution(t, remoteLocalID(t, out))
	ctx := context.Background()
	receipt, problem := remoteObservation(ctx, e, "status", nil)
	if problem != nil {
		t.Fatal(problem)
	}
	// A directory cannot be opened as the destination journal.
	a := testApp(&bytes.Buffer{}, &bytes.Buffer{})
	_, problem = a.collectRemoteResult(ctx, common{journalPath: f.root}, e, receipt, nil, true)
	if problem == nil || !bytes.Contains(mustRead(t, filepath.Join(f.root, "ssh-argv")), []byte("'result'")) {
		t.Fatalf("expected a write failure after result retrieval: %v", problem)
	}
	if _, err := os.Stat(filepath.Join(f.root, "source-ack")); !os.IsNotExist(err) {
		t.Fatal("source result acknowledged on failed local write")
	}
}

func TestMaintenanceTerminalAdmission(t *testing.T) {
	f := newRemoteFixture(t)
	path := filepath.Join(f.root, "receipt")
	if err := os.WriteFile(path, bytes.Replace(mustRead(t, path), []byte(`"state":"running"`), []byte(`"state":"completed"`), 1), 0600); err != nil {
		t.Fatal(err)
	}
	code, out := f.invoke("already done")
	if code != 0 {
		t.Fatal(out)
	}
	id := remoteLocalID(t, out)
	if code, out := f.command("", "inbox"); code != 0 || !strings.Contains(out, "remote_collection_pending") || !strings.Contains(out, `"await"`) {
		t.Errorf("missing collection action: %d %s", code, out)
	}
	a := testApp(&bytes.Buffer{}, &bytes.Buffer{})
	m := journalMaintenance{}
	c := common{configPath: f.config, journalPath: f.journal}
	m.collectRemote(context.Background(), a, c, f.journal)
	if code, out := f.command("", "inbox"); code != 0 || strings.Contains(out, "remote_collection_pending") {
		t.Errorf("still pending: %d %s", code, out)
	}
	log := filepath.Join(f.root, "ssh-argv")
	before := mustRead(t, log)
	m.collectRemote(context.Background(), a, c, f.journal)
	if !bytes.Equal(before, mustRead(t, log)) {
		t.Error("collected row contacted the source again")
	}
	if code, out := f.command("", "result", id, "--content"); code != 0 || out != "remote verified answer\n" {
		t.Fatalf("missing stored outcome: %d %s", code, out)
	}
}

func TestRemoteChildRecheckCollection(t *testing.T) {
	f := newRemoteFixture(t)
	path := filepath.Join(f.root, "result")
	if err := os.WriteFile(path, bytes.Replace(mustRead(t, path), []byte(`"outcome":{`), []byte(`"outcome":{"child_exit_recheck":true,`), 1), 0600); err != nil {
		t.Fatal(err)
	}
	code, out := f.invoke("task")
	if code != 0 {
		t.Fatal(out)
	}
	id := remoteLocalID(t, out)
	if code, out := f.command("", "await", id, "--content"); code != 0 || out != "remote verified answer\n" || !f.execution(t, id).ChildExitRecheck {
		t.Fatalf("child marker not retained: %d %s", code, out)
	}
}
