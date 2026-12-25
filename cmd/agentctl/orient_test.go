package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/store"
	"github.com/Git-on-my-level/agentctl/internal/testutil"
)

type fakeOrientGitResult struct {
	value string
	err   error
}

type fakeOrientGit map[string]fakeOrientGitResult

func (f fakeOrientGit) Run(_ context.Context, _ string, args ...string) (string, error) {
	result, ok := f[strings.Join(args, "\x00")]
	if !ok {
		return "", errors.New("unexpected git invocation: " + strings.Join(args, " "))
	}
	return result.value, result.err
}

func orientGitKey(args ...string) string { return strings.Join(args, "\x00") }

func TestInspectOrientWorkspaceReportsWorktreeWithoutFetching(t *testing.T) {
	invocations := fakeOrientGit{
		orientGitKey("rev-parse", "--is-inside-work-tree"):                               {value: "true"},
		orientGitKey("rev-parse", "--show-toplevel"):                                     {value: "/work/tree"},
		orientGitKey("rev-parse", "--absolute-git-dir"):                                  {value: "/work/repo/.git/worktrees/tree"},
		orientGitKey("rev-parse", "--git-common-dir"):                                    {value: "/work/repo/.git"},
		orientGitKey("rev-parse", "HEAD"):                                                {value: strings.Repeat("a", 40)},
		orientGitKey("symbolic-ref", "--quiet", "--short", "HEAD"):                       {value: "feature/orient"},
		orientGitKey("status", "--porcelain=v1", "--untracked-files=normal"):             {value: " M README.md"},
		orientGitKey("rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}"): {value: "origin/feature/orient"},
		orientGitKey("rev-list", "--left-right", "--count", "HEAD...@{upstream}"):        {value: "2\t3"},
	}
	deps := orientDependencies{getwd: func() (string, error) { return "/work/tree/subdir", nil }, git: invocations}
	got := inspectOrientWorkspace(context.Background(), deps)
	if got.Status != "ready" || got.WorktreeRoot != "/work/tree" || got.RepositoryName != "tree" {
		t.Fatalf("workspace=%+v", got)
	}
	if !got.LinkedWorktree || got.Branch != "feature/orient" || got.Detached || got.DirtyStatus != "dirty" {
		t.Fatalf("git projection=%+v", got)
	}
	if got.Upstream.Status != "ready" || got.Upstream.Ahead != 2 || got.Upstream.Behind != 3 {
		t.Fatalf("upstream=%+v", got.Upstream)
	}
	for invocation := range invocations {
		if strings.Contains(invocation, "fetch") {
			t.Fatalf("test fixture unexpectedly permits fetch: %q", invocation)
		}
	}
}

func TestInspectOrientWorkspaceDistinguishesUnknownAndNotRepository(t *testing.T) {
	t.Run("git unavailable", func(t *testing.T) {
		deps := orientDependencies{getwd: func() (string, error) { return "/work", nil }, git: fakeOrientGit{orientGitKey("rev-parse", "--is-inside-work-tree"): {err: errOrientGitUnavailable}}}
		got := inspectOrientWorkspace(context.Background(), deps)
		if got.Status != "unknown" || got.Reason != "git_unavailable" || got.DirtyStatus != "unknown" {
			t.Fatalf("workspace=%+v", got)
		}
	})
	t.Run("not repository", func(t *testing.T) {
		failure := &orientGitError{Err: &exec.ExitError{}, Diagnostic: "fatal: not a git repository"}
		deps := orientDependencies{getwd: func() (string, error) { return "/work", nil }, git: fakeOrientGit{orientGitKey("rev-parse", "--is-inside-work-tree"): {err: failure}}}
		got := inspectOrientWorkspace(context.Background(), deps)
		if got.Status != "not_repository" || got.Reason != "not_a_git_repository" {
			t.Fatalf("workspace=%+v", got)
		}
	})
}

func TestInspectOrientConfigurationUsesStaticExecutableHealth(t *testing.T) {
	root := testutil.TempDir(t)
	executable := filepath.Join(root, "codex")
	if err := os.WriteFile(executable, []byte("fixture"), 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "config.json")
	cfg := `{"schema_version":1,"default_profile":"fleet","profiles":{"fleet":{"adapters":{"codex":{"executable":` + strconvQuote(executable) + `}},"route":{"this_host":"air","hosts":{"studio":"host-studio"},"placement":{"kind":"local"}}}}}`
	if err := os.WriteFile(configPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	deps := defaultOrientDependencies()
	configuration, authorities, adapters := inspectOrientConfiguration(common{configPath: configPath}, deps)
	if configuration.Status != "ready" || configuration.Profile != "fleet" || configuration.Route.Status != "ready" || configuration.Route.ThisHost != "air" {
		t.Fatalf("configuration=%+v", configuration)
	}
	if len(authorities) != 2 || authorities[0].Kind != "native" || authorities[0].Health != "healthy" || authorities[1].Health != "unconfigured" {
		t.Fatalf("authorities=%+v", authorities)
	}
	if len(adapters) != 1 || adapters[0].Name != "codex" || adapters[0].Health != "healthy" || adapters[0].HealthBasis != "executable_present" {
		t.Fatalf("adapters=%+v", adapters)
	}
	if !strings.Contains(authorities[0].HealthBasis, "local_executable") {
		t.Fatalf("health basis does not delimit claim: %+v", authorities[0])
	}
}

func TestDiscoveredOrientAdaptersCoverEveryKnownNativeAdapter(t *testing.T) {
	installed := map[string]string{
		"agy":          "/fake/bin/agy",
		"agentctl":     "/fake/bin/agentctl",
		"claude":       "/fake/bin/claude",
		"codex":        "/fake/bin/codex",
		"cursor-agent": "/fake/bin/cursor-agent",
		"devin":        "/fake/bin/devin",
		"grok":         "/fake/bin/grok",
		"hermes":       "/fake/bin/hermes",
		"omp":          "/fake/bin/omp",
		"openclaw":     "/fake/bin/openclaw",
		"opencode":     "/fake/bin/opencode",
		"zcode":        "/fake/bin/zcode",
	}
	deps := orientDependencies{lookPath: func(name string) (string, error) {
		if path, ok := installed[name]; ok {
			return path, nil
		}
		return "", errors.New("executable not found")
	}}
	want := []struct{ name, executable string }{
		{"antigravity", "agy"}, {"antigravity-cloud", "agy"}, {"claude", "claude"}, {"codex", "codex"}, {"codex-cloud", "codex"}, {"claude-cloud", "claude"}, {"cursor-cloud", "agentctl"}, {"cursor", "cursor-agent"}, {"devin", "devin"}, {"devin-cloud", "devin"}, {"grok", "grok"}, {"hermes", "hermes"}, {"omp", "omp"}, {"openclaw", "openclaw"}, {"opencode", "opencode"}, {"zcode", "zcode"},
	}
	adapters := discoveredOrientAdapters(deps)
	if len(adapters) != len(want) {
		t.Fatalf("adapters=%+v", adapters)
	}
	for i, item := range want {
		got := adapters[i]
		if got.Name != item.name || got.Authority != "native" || got.ConfigurationStatus != "discovered" || got.Health != "healthy" || got.HealthBasis != "executable_present" || got.Executable != installed[item.executable] {
			t.Fatalf("adapter %d = %+v", i, got)
		}
	}

	a := testApp(&bytes.Buffer{}, &bytes.Buffer{})
	_, problem := a.adapterForIntrospection("agentctl-test-unknown-adapter", common{})
	if problem == nil {
		t.Fatal("adapterForIntrospection resolved an unknown adapter")
	}
	knownAdapters, ok := problem.Details["known_adapters"].([]string)
	if !ok {
		t.Fatalf("known_adapters detail missing or not []string: %#v", problem.Details["known_adapters"])
	}
	discovered := make(map[string]orientAdapter, len(adapters))
	for _, value := range adapters {
		discovered[value.Name] = value
	}
	for _, name := range knownAdapters {
		if name == "generic-process" || name == "multica" {
			continue
		}
		got, found := discovered[name]
		if !found || got.Health != "healthy" || got.HealthBasis != "executable_present" {
			t.Fatalf("capabilities-known native adapter %q missing from healthy orient discovery: %+v", name, got)
		}
	}

	delete(installed, "devin")
	delete(installed, "zcode")
	adapters = discoveredOrientAdapters(deps)
	for i, item := range want {
		got := adapters[i]
		if item.executable == "devin" || item.name == "zcode" {
			if got.Name != item.name || got.ConfigurationStatus != "unconfigured" || got.Health != "unconfigured" || got.Reason != "executable_not_discovered" || got.Executable != "" {
				t.Fatalf("missing executable did not stay unconfigured: %+v", got)
			}
			continue
		}
		if got.Health != "healthy" {
			t.Fatalf("installed executable lost health: %+v", got)
		}
	}

	for _, item := range want {
		value, problem := a.adapterForIntrospection(item.name, common{})
		if problem != nil || value == nil {
			t.Fatalf("adapterForIntrospection(%q) = %v, %v", item.name, value, problem)
		}
	}
}

func TestDiscoveredOrientAdaptersFindZCodeLegacyLauncher(t *testing.T) {
	home := testutil.TempDir(t)
	launcher := filepath.Join(home, ".zcode", "server", "agents", "glm", "zcode-agent")
	if err := os.MkdirAll(filepath.Dir(launcher), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(launcher, []byte("fixture"), 0o700); err != nil {
		t.Fatal(err)
	}
	deps := orientDependencies{
		lookPath: func(string) (string, error) { return "", errors.New("executable not found") },
		stat:     os.Stat,
		homeDir:  func() (string, error) { return home, nil },
	}
	var zcode orientAdapter
	for _, value := range discoveredOrientAdapters(deps) {
		if value.Name == "zcode" {
			zcode = value
		}
	}
	if zcode.ConfigurationStatus != "discovered" || zcode.Health != "healthy" || zcode.Executable != launcher {
		t.Fatalf("legacy launcher not discovered: %+v", zcode)
	}
	if err := os.Remove(launcher); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(launcher, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, value := range discoveredOrientAdapters(deps) {
		if value.Name == "zcode" && value.Reason != "executable_not_discovered" {
			t.Fatalf("directory at launcher path was discovered: %+v", value)
		}
	}
}

func TestInspectOrientConfigurationConfiguredAdaptersOverrideDiscovery(t *testing.T) {
	root := testutil.TempDir(t)
	executable := filepath.Join(root, "zcode")
	if err := os.WriteFile(executable, []byte("fixture"), 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "config.json")
	cfg := `{"schema_version":1,"default_profile":"fleet","profiles":{"fleet":{"adapters":{"zcode":{"executable":` + strconvQuote(executable) + `}}}}}`
	if err := os.WriteFile(configPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	deps := defaultOrientDependencies()
	deps.lookPath = func(string) (string, error) { return "", errors.New("no executables on PATH") }
	_, authorities, adapters := inspectOrientConfiguration(common{configPath: configPath}, deps)
	if len(adapters) != 1 || adapters[0].Name != "zcode" || adapters[0].ConfigurationStatus != "configured" || adapters[0].Health != "healthy" {
		t.Fatalf("configured adapters did not override discovery: %+v", adapters)
	}
	if len(authorities) != 2 || authorities[0].Kind != "native" || authorities[0].Health != "healthy" {
		t.Fatalf("authorities=%+v", authorities)
	}
}

func strconvQuote(value string) string {
	data, _ := json.Marshal(value)
	return string(data)
}

func TestInspectOrientExecutionsMatchesOnlyCurrentWorkspace(t *testing.T) {
	root := testutil.TempDir(t)
	journalPath := filepath.Join(root, "state", "journal.db")
	now := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	journal, err := store.Open(journalPath, store.Options{Clock: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(root, "checkout")
	other := filepath.Join(root, "other")
	for _, cwd := range []*string{orientStringPointer(workspace), orientStringPointer(filepath.Join(workspace, "subdir")), orientStringPointer(other), nil} {
		value := orientTestExecution(now)
		value.CWD = cwd
		if _, _, err := journal.CreateExecution(context.Background(), value, contracts.MutationKey{}); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Second)
	}
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	a := testApp(&bytes.Buffer{}, &bytes.Buffer{})
	got := a.inspectOrientExecutions(context.Background(), common{journalPath: journalPath}, orientWorkspace{Status: "ready", CWD: workspace, WorktreeRoot: workspace}, 10)
	if got.JournalStatus != "ready" || got.Matched != 2 || got.Returned != 2 || len(got.Active) != 2 || len(got.Recent) != 0 || got.Unscoped != 1 {
		t.Fatalf("executions=%+v", got)
	}
	if got.Active[0].Labels == nil {
		t.Fatalf("nil labels leaked into deterministic output: %+v", got)
	}
	bounded := a.inspectOrientExecutions(context.Background(), common{journalPath: journalPath}, orientWorkspace{Status: "ready", CWD: workspace, WorktreeRoot: workspace}, 1)
	if bounded.Matched != 2 || bounded.Returned != 1 || len(bounded.Active) != 1 || len(bounded.Recent) != 0 {
		t.Fatalf("end-to-end limit did not bound returned records: %+v", bounded)
	}
}

func TestSelectOrientExecutionsLimitBoundsAllReturnedRecords(t *testing.T) {
	now := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	matched := []model.Execution{
		{Adapter: "oldest-active", State: model.StateRunning, UpdatedAt: now},
		{Adapter: "newer-active", State: model.StateWaiting, UpdatedAt: now.Add(time.Second)},
		{Adapter: "newest-active", State: model.StateAttention, UpdatedAt: now.Add(2 * time.Second)},
	}
	active, recent := selectOrientExecutions(matched, 1)
	if len(active)+len(recent) != 1 || len(active) != 1 || active[0].Adapter != "newest-active" {
		t.Fatalf("limit did not bound active output: active=%+v recent=%+v", active, recent)
	}
}

func TestSelectOrientExecutionsActiveFirstThenNewestTerminal(t *testing.T) {
	now := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	terminalAt := now.Add(4 * time.Second)
	matched := []model.Execution{
		{Adapter: "older-active", State: model.StateRunning, UpdatedAt: now},
		{Adapter: "older-terminal", State: model.StateCompleted, UpdatedAt: now.Add(time.Second), TerminalAt: &terminalAt},
		{Adapter: "newer-active", State: model.StateWaiting, UpdatedAt: now.Add(2 * time.Second)},
		{Adapter: "newer-terminal", State: model.StateFailed, UpdatedAt: now.Add(3 * time.Second), TerminalAt: &terminalAt},
	}
	active, recent := selectOrientExecutions(matched, 3)
	if len(active) != 2 || active[0].Adapter != "newer-active" || active[1].Adapter != "older-active" {
		t.Fatalf("active selection=%+v", active)
	}
	if len(recent) != 1 || recent[0].Adapter != "newer-terminal" || len(active)+len(recent) != 3 {
		t.Fatalf("terminal fill active=%+v recent=%+v", active, recent)
	}
	active, recent = selectOrientExecutions(matched, 0)
	if active == nil || recent == nil || len(active)+len(recent) != 0 {
		t.Fatalf("zero limit must return deterministic empty arrays: active=%#v recent=%#v", active, recent)
	}
}

func orientTestExecution(now time.Time) model.Execution {
	return model.Execution{Authority: model.AuthorityNative, Adapter: "codex", Mode: model.ModeDirect, Acquisition: model.AcquisitionLaunched, State: model.StateRunning, Liveness: model.LivenessAlive, SourceBindings: []model.SourceBinding{}, Capabilities: model.CapabilitySnapshot{NegotiatedAt: now, AdapterVersion: "test", Items: []model.CapabilityItem{}}, Supersedes: []ids.ExecutionID{}, Observation: model.Observation{Source: model.ObservationNativeStream, Integrity: model.IntegrityVerified, ObservedAt: now}}
}

func orientStringPointer(value string) *string { return &value }

func TestOrientMissingStateIsVisibleAndReadOnly(t *testing.T) {
	root := testutil.TempDir(t)
	configPath := filepath.Join(root, "missing-config.json")
	journalPath := filepath.Join(root, "missing-state", "journal.db")
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	if code := a.run(context.Background(), []string{"--config", configPath, "--journal", journalPath, "orient"}); code != 0 {
		t.Fatalf("exit=%d output=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	var document struct {
		Result orientReport `json:"result"`
		Next   []struct {
			Mutates bool `json:"mutates"`
		} `json:"next_actions"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	if document.Result.Configuration.Status != "unconfigured" || document.Result.Executions.JournalStatus != "unconfigured" {
		t.Fatalf("missing state was not classified: %s", stdout.String())
	}
	if len(document.Result.Executions.Active) != 0 || len(document.Result.Executions.Recent) != 0 {
		t.Fatalf("missing journal did not render empty arrays: %s", stdout.String())
	}
	for _, action := range document.Next {
		if action.Mutates {
			t.Fatalf("orient suggested mutating action: %s", stdout.String())
		}
	}
	if _, err := os.Stat(filepath.Dir(journalPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only orient created journal parent: %v", err)
	}
}

func TestParseOrient(t *testing.T) {
	if limit, problem := parseOrient([]string{"--limit", "25"}); problem != nil || limit != 25 {
		t.Fatalf("limit=%d problem=%v", limit, problem)
	}
	for _, args := range [][]string{{"--limit", "0"}, {"--limit"}, {"--unknown"}} {
		if _, problem := parseOrient(args); problem == nil {
			t.Fatalf("args=%v accepted", args)
		}
	}
}
