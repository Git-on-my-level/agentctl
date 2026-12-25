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

	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/skillpack"
	"github.com/Git-on-my-level/agentctl/internal/testutil"
	"github.com/Git-on-my-level/agentctl/internal/updatecheck"
)

func TestUpdateNowWithoutOptionalConfigDoesNotFailOrCreateConfig(t *testing.T) {
	root := testutil.TempDir(t)
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("AGENTCTL_CONFIG", "")
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	a.getenv = os.Getenv
	// The test binary has a development version, so release discovery is skipped;
	// this exercises the real command's optional skill phase without networking.
	if code := a.run(context.Background(), []string{"update", "now"}); code != 0 {
		t.Fatalf("exit=%d output=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), `"ok":true`) || !strings.Contains(stdout.String(), `"updated":false`) {
		t.Fatalf("unexpected result: %s", stdout.String())
	}
	if _, err := os.Stat(filepath.Join(root, "config")); !os.IsNotExist(err) {
		t.Fatalf("optional config was created or inaccessible: %v", err)
	}
}

func TestUpdateNowFailureAlwaysHasSafeDiagnostic(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		code string
	}{
		{"classified", &updatecheck.ApplyError{Code: "release_check_failed", Stage: "release_check_failed", ExitCode: -1, Retryable: true, SafeCause: "release lookup returned HTTP 403", Cause: errors.New("secret /private/path")}, "release_check_failed"},
		{"busy lock", &updatecheck.ApplyError{Code: "state_lock_failed", Stage: "state_lock_failed", ExitCode: -1, Retryable: true, SafeCause: "update state lock could not be acquired", Cause: errors.New("secret /private/path")}, "state_lock_failed"},
		{"unexpected", errors.New("secret /private/path"), "unexpected_update_failure"},
	} {
		t.Run(test.name, func(t *testing.T) {
			problem := mapUpdateApplyError(test.err)
			if problem.Details["update_error_code"] != test.code || problem.Details["safe_cause"] == "" {
				t.Fatalf("missing safe diagnostic: %#v", problem)
			}
			encoded, err := json.Marshal(problem)
			if err != nil || bytes.Contains(encoded, []byte("secret")) || bytes.Contains(encoded, []byte("/private/path")) {
				t.Fatalf("unsafe update error: %s (%v)", encoded, err)
			}
		})
	}
}

func TestInstalledBinaryReconcilesStateAfterManualInstall(t *testing.T) {
	root := testutil.TempDir(t)
	t.Setenv("HOME", root)
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	statePath := filepath.Join(root, "state", "agentctl", "update-state.json")
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, []byte(`{"schema_version":1,"checked_on":"2026-09-27","latest_version":"v0.10.2","installed_version":"v0.10.2"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	previousVersion := version
	version = "v0.11.1"
	t.Cleanup(func() { version = previousVersion })
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	a.getenv = os.Getenv
	if code := a.run(context.Background(), []string{"_update-installed"}); code != 0 {
		t.Fatalf("reconciliation exit=%d stderr=%s", code, stderr.String())
	}
	var state struct {
		InstalledVersion string `json:"installed_version"`
		LatestVersion    string `json:"latest_version"`
		CheckedOn        string `json:"checked_on"`
		InstalledAt      string `json:"installed_at"`
	}
	if err := json.Unmarshal(mustReadFile(t, statePath), &state); err != nil {
		t.Fatal(err)
	}
	if state.InstalledVersion != "v0.11.1" || state.LatestVersion != "v0.10.2" || state.CheckedOn != "2026-09-27" || state.InstalledAt != "" {
		t.Fatalf("unexpected reconciled state: %#v", state)
	}
}

func TestUpdateNowClassifiesUnsafeCopiedStateWithoutLeakingPath(t *testing.T) {
	root := testutil.TempDir(t)
	t.Setenv("HOME", root)
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	statePath := filepath.Join(root, "state", "agentctl", "update-state.json")
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, []byte(`{"schema_version":1,"installed_version":"v0.10.2"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	previousVersion := version
	version = "v0.11.1"
	t.Cleanup(func() { version = previousVersion })
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	a.getenv = os.Getenv
	if code := a.run(context.Background(), []string{"update", "now"}); code == 0 {
		t.Fatalf("unsafe state accepted: %s", stdout.String())
	}
	var response struct {
		Error struct {
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Error.Details["update_error_code"] != "state_read_failed" || response.Error.Details["safe_cause"] != "update state could not be read safely" || strings.Contains(stdout.String(), root) {
		t.Fatalf("unsafe diagnostic: %s", stdout.String())
	}
}

func TestAutomaticSkillsPreserveExplicitMissingAndMalformedConfigFailures(t *testing.T) {
	for _, kind := range []string{"flag-missing", "environment-missing", "malformed", "unsafe"} {
		t.Run(kind, func(t *testing.T) {
			root := testutil.TempDir(t)
			t.Setenv("HOME", root)
			t.Setenv("XDG_CONFIG_HOME", root)
			t.Setenv("AGENTCTL_CONFIG", "")
			path := filepath.Join(root, "agentctl", "config.json")
			c := common{}
			switch kind {
			case "flag-missing":
				c.configPath = path
			case "environment-missing":
				t.Setenv("AGENTCTL_CONFIG", path)
			default:
				if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				data := []byte("not valid json")
				mode := os.FileMode(0o600)
				if kind == "unsafe" {
					mode = 0o644
					data = []byte(`{"schema_version":1,"profiles":{}}`)
				}
				if err := os.WriteFile(path, data, mode); err != nil {
					t.Fatal(err)
				}
			}
			a := testApp(&bytes.Buffer{}, &bytes.Buffer{})
			if _, err := a.updateSkillsAutoClean(context.Background(), c, true); err == nil {
				t.Fatal("invalid configured selection was silently skipped")
			}
		})
	}
}

func TestUpdateNowHonorsExplicitMissingConfig(t *testing.T) {
	root := testutil.TempDir(t)
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("AGENTCTL_CONFIG", "")
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	a.getenv = os.Getenv
	if code := a.run(context.Background(), []string{"--config", filepath.Join(root, "explicit.json"), "update", "now"}); code == 0 {
		t.Fatalf("explicit missing config silently skipped: %s", stdout.String())
	}
	if !strings.Contains(stdout.String(), "apply Skill Hub update") {
		t.Fatalf("wrong failure: %s", stdout.String())
	}
}

func TestUpdateStatusAndWorkerKeepExplicitConfigSelection(t *testing.T) {
	root := testutil.TempDir(t)
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("AGENTCTL_CONFIG", filepath.Join(root, "missing-environment.json"))
	selected := filepath.Join(root, "explicit with spaces.json")
	if err := os.WriteFile(selected, []byte(`{"schema_version":1,"profiles":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	a.getenv = os.Getenv
	if code := a.run(context.Background(), []string{"--config", selected, "update", "status"}); code != 0 {
		t.Fatalf("status=%d %s", code, stdout.String())
	}
	var envelope struct {
		Result struct{ Skills map[string]any }
	}
	if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if err, present := envelope.Result.Skills["error"]; present {
		t.Fatalf("explicit config was lost: %v", err)
	}
	// Cross the actual child argv/parser boundary: a flag must still override an
	// inherited environment selection, including when its path contains spaces.
	command := updateWorkerCommand("agentctl", common{configPath: selected})
	parsed, rest, err := a.parseCommon(command.Args[1:])
	if err != nil || len(rest) != 1 || rest[0] != "_update-worker" || parsed.configPath != selected {
		t.Fatalf("worker selection lost: %#v %v %v", parsed, rest, err)
	}
	path, err := configPath(parsed)
	if err != nil || path != selected {
		t.Fatalf("worker path=%q err=%v", path, err)
	}
}

func TestUpdateStatusReportsFetchFailuresForSelectedSkillHub(t *testing.T) {
	configPath, home := configuredSkillSource(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	ctx := context.Background()
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	if code := a.run(ctx, []string{"--config", configPath, "skills", "reconcile", "--home", home}); code != 0 {
		t.Fatalf("reconcile exit=%d output=%s", code, stdout.String())
	}

	type skillsStatus struct {
		Healthy            bool                     `json:"healthy"`
		Changed            *int                     `json:"changed"`
		LastAttempt        *skillpack.UpdateAttempt `json:"last_attempt"`
		LastAttemptMatches *bool                    `json:"last_attempt_matches_selection"`
	}
	readStatus := func() skillsStatus {
		t.Helper()
		stdout.Reset()
		if code := a.run(ctx, []string{"--config", configPath, "update", "status"}); code != 0 {
			t.Fatalf("status exit=%d output=%s", code, stdout.String())
		}
		var envelope struct {
			Result struct {
				Skills skillsStatus `json:"skills"`
			} `json:"result"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		return envelope.Result.Skills
	}
	if status := readStatus(); !status.Healthy || status.Changed == nil || *status.Changed != 0 {
		t.Fatalf("expected a healthy checkout and install: %s", stdout.String())
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	remote := cfg.Skills.Source.Remote
	unavailable := remote + "-unavailable"
	if err := os.Rename(remote, unavailable); err != nil {
		t.Fatal(err)
	}
	if _, err := a.updateSkillsAutoClean(ctx, common{configPath: configPath}, true); err == nil {
		t.Fatal("update succeeded with the Git remote unavailable")
	}
	if status := readStatus(); status.Healthy || status.Changed == nil || *status.Changed != 0 ||
		status.LastAttempt == nil || status.LastAttempt.Succeeded ||
		status.LastAttemptMatches == nil || !*status.LastAttemptMatches {
		t.Fatalf("expected a failed attempt and a clean local plan: %s", stdout.String())
	}

	if err := os.Rename(unavailable, remote); err != nil {
		t.Fatal(err)
	}
	if _, err := a.updateSkillsAutoClean(ctx, common{configPath: configPath}, true); err != nil {
		t.Fatal(err)
	}
	if status := readStatus(); !status.Healthy || status.LastAttempt == nil || !status.LastAttempt.Succeeded {
		t.Fatalf("expected health to recover after a successful update: %s", stdout.String())
	}

	alternateConfig := filepath.Join(filepath.Dir(configPath), "alternate.json")
	cfg.Skills.Source.Ref = "alternate"
	if err := config.Save(alternateConfig, cfg, false); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if code := a.run(ctx, []string{"--config", alternateConfig, "skills", "update", "--home", home}); code == 0 {
		t.Fatalf("update unexpectedly accepted a different ref: %s", stdout.String())
	}
	if status := readStatus(); !status.Healthy || status.LastAttempt == nil || status.LastAttempt.Succeeded ||
		status.LastAttemptMatches == nil || *status.LastAttemptMatches {
		t.Fatalf("expected the alternate failure to leave this selection healthy: %s", stdout.String())
	}
}

func TestUpdateStatusAndDoctorSkipDevBuildWithoutStaleLatest(t *testing.T) {
	root := testutil.TempDir(t)
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	statePath := filepath.Join(root, "state", "agentctl", "update-state.json")
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, []byte(`{"schema_version":1,"latest_version":"v0.10.2","checked_on":"2026-09-01","installed_version":"v0.14.0"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	previous := version
	version = "v0.14.0-1-g073be4b"
	t.Cleanup(func() { version = previous })
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	a.getenv = os.Getenv
	if code := a.run(context.Background(), []string{"update", "status"}); code != 0 {
		t.Fatalf("status exit=%d %s %s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), `"update_check":"skipped_dev_build"`) || strings.Contains(stdout.String(), `"latest_version":"v0.10.2"`) {
		t.Fatalf("status still presents a stale latest: %s", stdout.String())
	}
	cached, err := os.ReadFile(statePath)
	if err != nil || !bytes.Contains(cached, []byte(`"latest_version":"v0.10.2"`)) {
		t.Fatalf("status rewrote the cache: %s %v", cached, err)
	}
	stdout.Reset()
	if code := a.run(context.Background(), []string{"doctor", "--static", "--adapter", "generic-process"}); code != 0 {
		t.Fatalf("doctor exit=%d %s %s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), `"update_check":"skipped_dev_build"`) || strings.Contains(stdout.String(), "v0.10.2") {
		t.Fatalf("doctor update projection: %s", stdout.String())
	}
}

func TestUpdateStatusShowsPendingOwnersReadOnly(t *testing.T) {
	root := testutil.TempDir(t)
	t.Setenv("XDG_STATE_HOME", root)
	statePath, _, err := updatecheck.DefaultPaths(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		t.Fatal(err)
	}
	data := []byte(`{"schema_version":1,"pending":{"version":"v0.99.0","explicit":true,"waiting_on":["pid:1"]}}`)
	if err := os.WriteFile(statePath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"json", "text"} {
		var stdout, stderr bytes.Buffer
		a := testApp(&stdout, &stderr)
		a.getenv = os.Getenv
		a.liveOwners = func() ([]string, error) { return []string{"pid:101", "pid:202"}, nil }
		if code := a.run(context.Background(), []string{"--output", format, "update", "status"}); code != 0 {
			t.Fatalf("%d %s", code, stdout.String())
		}
		if !strings.Contains(stdout.String(), "v0.99.0") || !strings.Contains(stdout.String(), "pid:202") {
			t.Fatalf("missing pending details: %s", stdout.String())
		}
		if got := mustReadFile(t, statePath); !bytes.Equal(got, data) {
			t.Fatal("status mutated pending state")
		}
	}
}

func TestInvocationHandsOffPendingWithoutWaitingForInstall(t *testing.T) {
	root := testutil.TempDir(t)
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("AGENTCTL_UPDATE_MODE", "notify")
	path, _, _ := updatecheck.DefaultPaths(os.Getenv)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"schema_version":1,"pending":{"version":"v0.99.0","explicit":true,"waiting_on":[]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	a.getenv = os.Getenv
	started, finish, installed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	a.startUpdateWorker = func(common) error {
		close(started)
		go func() { <-finish; close(installed) }()
		return nil
	}
	returned := make(chan struct{})
	go func() { a.run(context.Background(), []string{"dispatch", "--key", "maintenance"}); close(returned) }()
	select {
	case <-returned:
	case <-time.After(time.Second):
		close(finish)
		<-returned
		t.Fatal("invocation waited for pending install")
	}
	select {
	case <-started:
	default:
		close(finish)
		t.Fatal("pending installation was not handed off to worker")
	}
	select {
	case <-installed:
		t.Fatal("install completed before being released")
	default:
	}
	close(finish)
	<-installed
	// With no pending request even spawning the worker is unnecessary.
	if err := os.WriteFile(path, []byte(`{"schema_version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	a.startUpdateWorker = func(common) error { t.Fatal("worker spawned without pending request"); return nil }
	a.resumePendingUpdate(common{})
}

func TestInstallSelfValidationAndEmbeddedInstaller(t *testing.T) {
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	if code := a.run(context.Background(), []string{"_install-self"}); code != 2 || !strings.Contains(stderr.String(), "AGENTCTL_INSTALL_STAGE=validation") {
		t.Fatalf("missing args: code=%d stderr=%q", code, stderr.String())
	}
	if os.Geteuid() == 0 {
		t.Skip("embedded install.sh refuses UID 0")
	}

	// Build the real binary and run its _install-self against an isolated HOME + prefix.
	tmp := testutil.TempDir(t)
	home := filepath.Join(tmp, "home")
	prefix := filepath.Join(tmp, "prefix")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	candidate := filepath.Join(tmp, "agentctl-candidate")
	build := exec.Command("go", "build", "-o", candidate, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build candidate: %v\n%s", err, out)
	}
	cmd := exec.Command(candidate, "_install-self", "--prefix", prefix, "--name", "agentctl")
	cmd.Env = append(os.Environ(), "HOME="+home, "XDG_STATE_HOME="+filepath.Join(tmp, "state"), "AGENTCTL_UPDATE_MODE=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("_install-self failed: %v\n%s", err, out)
	}
	installed := filepath.Join(prefix, "bin", "agentctl")
	manifest := filepath.Join(prefix, "share", "agentctl", "install-manifest")
	if _, err := os.Stat(installed); err != nil {
		t.Fatalf("installed binary missing: %v", err)
	}
	if data, err := os.ReadFile(manifest); err != nil || !strings.Contains(string(data), "target="+installed) {
		t.Fatalf("manifest=%q err=%v", data, err)
	}
}
