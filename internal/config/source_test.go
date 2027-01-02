package config

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/testutil"
)

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=Agentctl Test", "GIT_AUTHOR_EMAIL=agentctl@example.invalid", "GIT_COMMITTER_NAME=Agentctl Test", "GIT_COMMITTER_EMAIL=agentctl@example.invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func sourceFixture(t *testing.T) (remote, author, configPath, checkout string) {
	t.Helper()
	root := testutil.TempDir(t)
	remote = filepath.Join(root, "remote.git")
	if err := os.Mkdir(remote, 0o700); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, remote, "init", "--bare", "--quiet")
	author = filepath.Join(root, "author")
	if err := os.Mkdir(author, 0o700); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, author, "init", "--quiet", "--initial-branch", "main")
	if err := os.WriteFile(filepath.Join(author, defaultSourceBundle), []byte(validBundle+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, author, "add", defaultSourceBundle)
	runGitTest(t, author, "commit", "--quiet", "-m", "initial")
	runGitTest(t, author, "remote", "add", "origin", remote)
	runGitTest(t, author, "push", "--quiet", "-u", "origin", "main")
	configPath = filepath.Join(root, "runtime", "config.json")
	checkout = filepath.Join(root, "managed", "config-source")
	return remote, author, configPath, checkout
}

func TestSourceInitUpdateAndStatusAreDeterministic(t *testing.T) {
	remote, author, configPath, checkout := sourceFixture(t)
	ctx := context.Background()
	now := time.Date(2026, 8, 12, 1, 2, 3, 0, time.UTC)
	update, err := InitSource(ctx, configPath, SourceSpec{Remote: remote, Ref: "main", CheckoutPath: checkout}, now)
	if err != nil {
		t.Fatal(err)
	}
	if !update.Changed || !update.Status.Configured || !update.Status.InSync || update.Status.AppliedCommit == "" {
		t.Fatalf("unexpected init: %#v", update)
	}
	info, err := os.Stat(configPath)
	if err != nil || info.Mode().Perm() != ConfigFileMode {
		t.Fatalf("live config mode=%v err=%v", info.Mode().Perm(), err)
	}
	statePath, err := SourceStatePath(configPath)
	if err != nil {
		t.Fatal(err)
	}
	stateInfo, err := os.Stat(statePath)
	if err != nil || stateInfo.Mode().Perm() != ConfigFileMode {
		t.Fatalf("state mode=%v err=%v", stateInfo.Mode().Perm(), err)
	}

	if err := os.WriteFile(filepath.Join(author, "README.md"), []byte("private config source\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, author, "add", "README.md")
	runGitTest(t, author, "commit", "--quiet", "-m", "docs")
	runGitTest(t, author, "push", "--quiet", "origin", "main")
	second, err := UpdateSource(ctx, configPath, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if !second.Changed || !second.Status.InSync || second.Status.AppliedCommit == update.Status.AppliedCommit {
		t.Fatalf("unexpected update: %#v", second)
	}
	third, err := UpdateSource(ctx, configPath, now.Add(2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if third.Changed || !third.Status.InSync {
		t.Fatalf("idempotent update=%#v", third)
	}
	if third.Status.LastAppliedAt == nil || second.Status.LastAppliedAt == nil || !third.Status.LastAppliedAt.Equal(*second.Status.LastAppliedAt) {
		t.Fatalf("idempotent update changed last_applied_at: second=%#v third=%#v", second.Status.LastAppliedAt, third.Status.LastAppliedAt)
	}
}

func TestSourceInitSafelyEnrichesExistingLiveConfig(t *testing.T) {
	remote, _, configPath, checkout := sourceFixture(t)
	existing := Config{
		SchemaVersion:  SchemaVersion,
		DefaultProfile: "private",
		Profiles: map[string]Profile{
			"private": {
				Multica: &Multica{
					Executable:  "/opt/bin/multica",
					Profile:     "operator",
					WorkspaceID: "workspace-1",
					ServerURL:   "https://coord.example",
					AppURL:      "https://coord.example",
				},
			},
		},
	}
	if err := Save(configPath, existing, false); err != nil {
		t.Fatal(err)
	}
	update, err := InitSource(context.Background(), configPath, SourceSpec{Remote: remote, CheckoutPath: checkout}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !update.Changed || !update.Status.InSync {
		t.Fatalf("unexpected init: %#v", update)
	}
	materialized, err := Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	profile := materialized.Profiles["private"]
	if profile.Multica == nil || profile.AgentPreferences == nil || profile.Adapters["codex"].Executable != "/opt/bin/codex" {
		t.Fatalf("existing config was not safely enriched: %#v", materialized)
	}
}

func TestSourceInitRejectsChangesToExistingLiveValues(t *testing.T) {
	remote, _, configPath, checkout := sourceFixture(t)
	existing := Config{SchemaVersion: SchemaVersion, DefaultProfile: "private", Profiles: map[string]Profile{"private": {Adapters: map[string]Adapter{"codex": {Executable: "/different/codex"}}}}}
	if err := Save(configPath, existing, false); err != nil {
		t.Fatal(err)
	}
	if _, err := InitSource(context.Background(), configPath, SourceSpec{Remote: remote, CheckoutPath: checkout}, time.Now()); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "never replace or remove") {
		t.Fatalf("conflicting init error=%v", err)
	}
	got, err := Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if got.Profiles["private"].Adapters["codex"].Executable != "/different/codex" {
		t.Fatalf("conflicting init changed live config: %#v", got)
	}
	if _, err := os.Lstat(checkout); !os.IsNotExist(err) {
		t.Fatalf("conflicting init activated checkout: %v", err)
	}
}

func TestSourceUpdateFailsClosedOnLiveOrCheckoutDrift(t *testing.T) {
	remote, _, configPath, checkout := sourceFixture(t)
	ctx := context.Background()
	if _, err := InitSource(ctx, configPath, SourceSpec{Remote: remote, CheckoutPath: checkout}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte(strings.Replace(validBundle, "/opt/bin/codex", "/different/codex", 1)), ConfigFileMode); err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateSource(ctx, configPath, time.Now()); err == nil || !strings.Contains(err.Error(), "live config drifted") {
		t.Fatalf("live drift error=%v", err)
	}
	// Restore the exact materialized bytes, then introduce checkout drift.
	statePath, _ := SourceStatePath(configPath)
	state, err := LoadSourceState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	bundle, _, err := LoadBundle(filepath.Join(checkout, defaultSourceBundle))
	if err != nil {
		t.Fatal(err)
	}
	if err := Save(configPath, MaterializeBundle(bundle), true); err != nil {
		t.Fatal(err)
	}
	state.LiveSHA256, err = sourceConfigSHA256(MaterializeBundle(bundle))
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveSourceState(statePath, state, true); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, "local.txt"), []byte("drift"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateSource(ctx, configPath, time.Now()); err == nil || !strings.Contains(err.Error(), "local changes") {
		t.Fatalf("checkout drift error=%v", err)
	}
}

// The operator's git rules can rewrite a configured SCP-style remote to a
// different transport. The checkout must still count as the managed one.
func TestSourceUpdateAcceptsInsteadOfRewrittenRemote(t *testing.T) {
	remote, _, configPath, checkout := sourceFixture(t)
	ctx := context.Background()
	gitconfig := filepath.Join(t.TempDir(), "gitconfig")
	rewrite := "[url \"" + filepath.Dir(remote) + "/\"]\n\tinsteadOf = git@agentctl-test.invalid:\n"
	if err := os.WriteFile(gitconfig, []byte(rewrite), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", gitconfig)
	spec := SourceSpec{Remote: "git@agentctl-test.invalid:" + filepath.Base(remote), Ref: "main", CheckoutPath: checkout}
	if _, err := InitSource(ctx, configPath, spec, time.Now()); err != nil {
		t.Fatal(err)
	}
	update, err := UpdateSource(ctx, configPath, time.Now())
	if err != nil {
		t.Fatalf("update through insteadOf remote: %v", err)
	}
	if update.Changed || !update.Status.InSync {
		t.Fatalf("unexpected update: %#v", update)
	}
}

// A checkout with a second stored origin URL must not pass as managed: fetch
// would use the first URL while a check on the last one would look clean.
func TestSourceUpdateRejectsCheckoutWithExtraOriginURL(t *testing.T) {
	remote, _, configPath, checkout := sourceFixture(t)
	ctx := context.Background()
	if _, err := InitSource(ctx, configPath, SourceSpec{Remote: remote, Ref: "main", CheckoutPath: checkout}, time.Now()); err != nil {
		t.Fatal(err)
	}
	// Git fetches from the first value, but `config --get` reads the last one.
	// Put the other URL first so only a check of every value sees it.
	other := filepath.Join(filepath.Dir(remote), "other.git")
	runGitTest(t, checkout, "config", "--replace-all", "remote.origin.url", other)
	runGitTest(t, checkout, "config", "--add", "remote.origin.url", remote)
	if _, err := UpdateSource(ctx, configPath, time.Now()); err == nil || !strings.Contains(err.Error(), "remote differs") {
		t.Fatalf("extra origin URL error=%v", err)
	}
	// An empty extra value is still a second URL.
	runGitTest(t, checkout, "config", "--replace-all", "remote.origin.url", remote)
	runGitTest(t, checkout, "config", "--add", "remote.origin.url", "")
	if _, err := UpdateSource(ctx, configPath, time.Now()); err == nil || !strings.Contains(err.Error(), "remote differs") {
		t.Fatalf("empty extra origin URL error=%v", err)
	}
}

func TestRestoreSourceRepairsOnlyLiveConfigWithoutFetching(t *testing.T) {
	remote, _, configPath, checkout := sourceFixture(t)
	ctx := context.Background()
	initial, err := InitSource(ctx, configPath, SourceSpec{Remote: remote, CheckoutPath: checkout}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, append(data, ' '), ConfigFileMode); err != nil {
		t.Fatal(err)
	}
	restored, err := RestoreSource(ctx, configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !restored.Changed || !restored.Status.InSync || restored.Status.AppliedCommit != initial.Status.AppliedCommit {
		t.Fatalf("unexpected restore: %#v", restored)
	}
}

func TestSourceStatusAndRestoreDetectUnsafeLiveConfigMode(t *testing.T) {
	remote, _, configPath, checkout := sourceFixture(t)
	ctx := context.Background()
	if _, err := InitSource(ctx, configPath, SourceSpec{Remote: remote, CheckoutPath: checkout}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(configPath, 0o644); err != nil {
		t.Fatal(err)
	}
	status, err := SourceStatusReadOnly(ctx, configPath)
	if err != nil {
		t.Fatal(err)
	}
	if status.InSync || !containsString(status.Drift, "live_config_unmanaged_or_invalid") {
		t.Fatalf("unsafe live config was not reported as drift: %#v", status)
	}
	restored, err := RestoreSource(ctx, configPath)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !restored.Changed || !restored.Status.InSync || info.Mode().Perm() != ConfigFileMode {
		t.Fatalf("restore did not repair live mode: status=%#v mode=%o", restored.Status, info.Mode().Perm())
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestSourcePlanAndUnconfiguredStatusDoNotCreatePaths(t *testing.T) {
	root := testutil.TempDir(t)
	configPath := filepath.Join(root, "runtime", "config.json")
	checkout := filepath.Join(root, "checkout")
	plan, err := PlanSource(configPath, SourceSpec{Remote: "git@github.com:example/private.git", CheckoutPath: checkout}, "init")
	if err != nil {
		t.Fatal(err)
	}
	if plan.PlanEffects.Mutates || plan.PlanEffects.NetworkAccess || !plan.ApplyEffects.Mutates || !plan.ApplyEffects.NetworkAccess || plan.RemoteValidated {
		t.Fatalf("plan=%#v", plan)
	}
	if _, err := os.Stat(filepath.Dir(configPath)); !os.IsNotExist(err) {
		t.Fatalf("plan created config parent: %v", err)
	}
	status, err := SourceStatusReadOnly(context.Background(), configPath)
	if err != nil {
		t.Fatal(err)
	}
	if status.Configured || !status.InSync {
		t.Fatalf("status=%#v", status)
	}
	if _, err := os.Stat(filepath.Dir(configPath)); !os.IsNotExist(err) {
		t.Fatalf("status created config parent: %v", err)
	}
}

func TestSourceInitInvalidBundleLeavesRetryableDestination(t *testing.T) {
	remote, author, configPath, checkout := sourceFixture(t)
	if err := os.WriteFile(filepath.Join(author, defaultSourceBundle), []byte(`{"schema_version":1,"profiles":{},"unknown":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, author, "add", defaultSourceBundle)
	runGitTest(t, author, "commit", "--quiet", "-m", "invalid")
	runGitTest(t, author, "push", "--quiet", "origin", "main")
	if _, err := InitSource(context.Background(), configPath, SourceSpec{Remote: remote, CheckoutPath: checkout}, time.Now()); err == nil {
		t.Fatal("invalid source unexpectedly initialized")
	}
	if _, err := os.Lstat(checkout); !os.IsNotExist(err) {
		t.Fatalf("failed init poisoned checkout destination: %v", err)
	}
	if _, err := os.Lstat(configPath); !os.IsNotExist(err) {
		t.Fatalf("failed init created live config: %v", err)
	}
}

func TestSourceUpdateRejectsNonFastForwardAndPreservesAppliedState(t *testing.T) {
	remote, author, configPath, checkout := sourceFixture(t)
	ctx := context.Background()
	initial, err := InitSource(ctx, configPath, SourceSpec{Remote: remote, CheckoutPath: checkout}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	runGitTest(t, author, "checkout", "--quiet", "--orphan", "replacement")
	runGitTest(t, author, "rm", "--quiet", "-rf", ".")
	if err := os.WriteFile(filepath.Join(author, defaultSourceBundle), []byte(strings.Replace(validBundle, "/opt/bin/codex", "/different/codex", 1)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, author, "add", defaultSourceBundle)
	runGitTest(t, author, "commit", "--quiet", "-m", "replacement history")
	// Rewrite main inside the fixture remote: the fleet's Git wrapper refuses force-pushes to main.
	runGitTest(t, author, "push", "--quiet", "origin", "HEAD:refs/heads/replacement")
	runGitTest(t, remote, "update-ref", "refs/heads/main", "refs/heads/replacement")
	if _, err := UpdateSource(ctx, configPath, time.Now()); !errors.Is(err, ErrConflict) {
		t.Fatalf("non-fast-forward error=%v, want conflict", err)
	}
	status, err := SourceStatusReadOnly(ctx, configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !status.InSync || status.AppliedCommit != initial.Status.AppliedCommit || status.CheckoutCommit != initial.Status.AppliedCommit {
		t.Fatalf("non-fast-forward changed applied state: %#v", status)
	}
}

func TestSourceUpdateSecuresGroupWritableManagedBundle(t *testing.T) {
	remote, author, configPath, checkout := sourceFixture(t)
	ctx := context.Background()
	if _, err := InitSource(ctx, configPath, SourceSpec{Remote: remote, CheckoutPath: checkout}, time.Now()); err != nil {
		t.Fatal(err)
	}
	bundlePath := filepath.Join(checkout, defaultSourceBundle)
	// A host with umask 0002 has Git check the bundle out group writable.
	if err := os.Chmod(bundlePath, 0o664); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadBundle(bundlePath); !errors.Is(err, ErrUnmanaged) {
		t.Fatalf("LoadBundle accepted a group-writable bundle: %v", err)
	}
	status, err := SourceStatusReadOnly(ctx, configPath)
	if err != nil {
		t.Fatal(err)
	}
	if status.InSync || !containsString(status.Drift, "checkout_bundle") {
		t.Fatalf("group-writable bundle was not reported as drift: %#v", status)
	}
	update, err := UpdateSource(ctx, configPath, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !update.Status.InSync || !update.Status.CheckoutClean {
		t.Fatalf("no-op update did not secure the bundle: %#v", update.Status)
	}

	// A fetched revision checked out group writable is secured too.
	if err := os.WriteFile(filepath.Join(author, "README.md"), []byte("docs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, author, "add", "README.md")
	runGitTest(t, author, "commit", "--quiet", "-m", "docs")
	runGitTest(t, author, "push", "--quiet", "origin", "main")
	if err := os.Chmod(bundlePath, 0o664); err != nil {
		t.Fatal(err)
	}
	update, err = UpdateSource(ctx, configPath, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !update.Changed || !update.Status.InSync {
		t.Fatalf("update did not stay in sync: %#v", update)
	}
	status, err = SourceStatusReadOnly(ctx, configPath)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	if !status.InSync || info.Mode().Perm()&0o022 != 0 {
		t.Fatalf("status=%#v bundle mode=%o", status, info.Mode().Perm())
	}
}

func TestSourceDiagnosticFormatting(t *testing.T) {
	if got := redactSourceGitText("task-list password=fixture-value ghp_" + "fixture-value"); got != "task-list [redacted] [redacted]" {
		t.Error("unexpected diagnostic")
	}
}
