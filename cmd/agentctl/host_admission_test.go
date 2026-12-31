package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/route"
	"github.com/Git-on-my-level/agentctl/internal/testutil"
)

func saturatedLoad() float64 { return float64(runtime.NumCPU()) }

func TestHostLoadSnapshotT3(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	cfgPath, _, a := setupRouteTestEnv(t, now, `{}`)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	profile := cfg.Profiles["fleet"]
	profile.Route.ThisHost = "m5-mbp"
	profile.Route.Hosts["air"] = "m4-air"

	if err := config.Save(cfgPath, cfg, true); err != nil {
		t.Fatal(err)
	}
	home := testutil.TempDir(t)
	a.getenv = func(k string) string {
		if k == "HOME" {
			return home
		}
		return ""
	}
	dir := filepath.Join(home, ".local/state/capacity")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	body := `{"schema_version":1,"generated_at":"2026-12-28T11:45:00Z","hosts":{"m1-mac-studio":{"load5":5.22,"cores":10},"m4-air":{"load5":7,"cores":8},"m5-mbp":{"load5":0,"cores":10},"unknown":{"load5":0,"cores":1}}}`
	for _, tc := range []struct{ name, data, override, want string }{
		{"missing", "", "", "m5-mbp"},
		{"fresh", body, "", "m1-mac-studio"},
		{"override", body, "air=0.6", "m4-air"},
		{"stale", strings.Replace(body, "11:45:00", "11:44:59", 1), "", "m5-mbp"},
		{"future", strings.Replace(body, "11:45:00", "12:01:00", 1), "", "m5-mbp"},
		{"bad cores", strings.Replace(body, `"cores":10`, `"cores":0`, 1), "", "m5-mbp"},
		{"missing load", strings.Replace(body, `"load5":5.22,`, "", 1), "", "m5-mbp"},
		{"malformed", body + "{", "", "m5-mbp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.data != "" {
				writeFanoutTestFile(t, dir, "host-load.json", tc.data, 0600)
			}
			args := []string{"route", "resolve", "--work", "coding", "--mode", "t3"}
			if tc.override != "" {
				args = append(args, "--linked-hosts", tc.override)
			}
			code, out, stderr := runRouteCLI(t, a, cfgPath, args...)
			var doc struct{ Result route.ResolveResult }
			if code != 0 || json.Unmarshal([]byte(out), &doc) != nil || doc.Result.Host != tc.want || (doc.Result.Placement == "linked_t3") != (tc.want != "m5-mbp") {
				t.Fatalf("exit %d: %s %s", code, out, stderr)
			}
			if tc.name == "fresh" && (len(doc.Result.LinkedHosts) != 2 || *doc.Result.LinkedHosts[0].LoadPerCPU != 0.522) {
				t.Fatalf("hosts %+v", doc.Result.LinkedHosts)
			}
		})
	}
}

func loadFixture(t *testing.T) (delegateFixture, string) {
	t.Helper()
	f := cloudFixture(t, "codex-cloud", "git@github.com:owner/project.git", "cat >/dev/null\n"+codexCloudJSONL, true)
	cfg, err := config.Load(f.config)
	if err != nil {
		t.Fatal(err)
	}
	profile := cfg.Profiles["test"]
	profile.RoutingPolicy = &config.RoutingPolicy{SchemaVersion: 1, WorkTypes: map[string]config.WorkTypePolicy{"coding": {CloudPools: []string{"cloud"}}}, StatePools: map[string]config.StatePoolPolicy{"code_only": {Priority: []string{"local", "cloud"}}}}
	cfg.Profiles["test"] = profile
	if err := config.Save(f.config, cfg, true); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENTCTL_ROUTE_OVERRIDES", filepath.Join(f.root, "overrides.json"))
	repo := filepath.Join(f.root, "clean")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "init", "--quiet", "-b", "main")
	runGit(t, repo, "remote", "add", "origin", "git@github.com:owner/project.git")
	runGit(t, repo, "-c", "user.name=Fixture", "-c", "user.email=test@example.org", "commit", "--no-gpg-sign", "--allow-empty", "-m", "published")
	runGit(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD")
	return f, repo
}

func TestHostLoadFanoutCloud(t *testing.T) {
	f, repo := loadFixture(t)
	writeFanoutTestFile(t, f.root, "task.md", "portable task", 0600)
	local := writeFanoutTestFile(t, f.root, "claude", "#!/bin/sh\ntouch '"+filepath.Join(f.root, "local")+"'\nexit 1\n", 0700)
	manifest := fanoutManifest{SchemaVersion: 1, State: "code_only", PromptFile: "task.md", Concurrency: 4}
	for range 20 {
		manifest.Children = append(manifest.Children, fanoutChild{CWD: repo, Adapter: "claude", Argv: []string{local, "-p", "--output-format", "json"}})
	}
	path := writeFanoutTestManifest(t, f.root, manifest)
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	a.load5 = saturatedLoad
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	code := a.run(ctx, []string{"--config", f.config, "--journal", f.journal, "fanout", "--manifest", path})
	var doc struct{ Result fanoutResult }
	if code != 0 || json.Unmarshal(stdout.Bytes(), &doc) != nil || len(doc.Result.Children) != 20 {
		t.Fatalf("exit %d %.1800s %.300s", code, stdout.String(), stderr.String())
	}
	for _, child := range doc.Result.Children {
		if child.Adapter != "codex-cloud" || !child.Recorded || child.State != model.StateCompleted {
			t.Fatalf("child %+v", child)
		}
	}
	if count := strings.Count(string(mustRead(t, f.count)), "launch"); count != 20 {
		t.Fatalf("cloud launches %d", count)
	}
	if _, err := os.Stat(filepath.Join(f.root, "local")); !os.IsNotExist(err) {
		t.Fatal("local claude started")
	}
}

func TestHostLoadDelegateAndCheckoutGuard(t *testing.T) {
	f, repo := loadFixture(t)
	a := testApp(&bytes.Buffer{}, &bytes.Buffer{})
	a.load5 = saturatedLoad
	plan := func(want string) {
		t.Helper()
		a.stdin = strings.NewReader("portable task")
		code, out, stderr := runRouteCLI(t, a, f.config, "--journal", f.journal, "delegate", "--plan", "--cwd", repo, "--prompt-stdin", "--request-json", `{"schema_version":1,"request_key":"guard","selector":{"work":"coding","state":"code_only"}}`)
		if (code == 0) != (want == "codex-cloud") || !strings.Contains(out+stderr, want) {
			t.Fatalf("%s: %d %.900s %s", want, code, out, stderr)
		}
	}
	plan("codex-cloud")
	writeFanoutTestFile(t, repo, "untracked", "dirty", 0600)
	plan("load_checkout_not_clean")
	runGit(t, repo, "add", "untracked")
	plan("load_checkout_not_clean")
	runGit(t, repo, "-c", "user.name=Fixture", "-c", "user.email=test@example.org", "commit", "--no-gpg-sign", "-m", "unpushed")
	plan("load_checkout_unpublished")
}

func TestHostLoadQueueAndKeepLocal(t *testing.T) {
	for _, keep := range []bool{false, true} {
		root := testutil.TempDir(t)
		script := writeFanoutTestFile(t, root, "agent", "#!/bin/sh\necho started > launched\necho '{\"type\":\"result\",\"status\":\"completed\",\"result\":\"ok\"}'\n", 0700)
		a := testApp(&bytes.Buffer{}, &bytes.Buffer{})
		c := common{journalPath: filepath.Join(root, "state", "journal.db")}
		id, err := fanoutExecutionID("")
		if err != nil {
			t.Fatal(err)
		}
		argv := []string{"--execution-id", id.String(), "--state", "prod_ro", "--adapter", "generic-process", "--cwd", root, "--timeout", "2s", "--", script}
		if keep {
			argv = append([]string{"--keep-local", "live account check"}, argv...)
		}
		calls := 0
		a.load5 = func() float64 {
			calls++
			if calls == 1 || keep {
				return saturatedLoad()
			}
			j, problem := a.openRead(c)
			if problem != nil {
				t.Fatal(problem)
			}
			e, err := j.GetExecution(context.Background(), id)
			j.Close()
			if err != nil || !e.ProviderQueued() || e.Admission.Bucket != hostLoadBucket || e.DeadlineAt != nil || e.Launch != nil {
				t.Fatalf("queue record %+v %v", e.Admission, err)
			}
			if _, err := os.Stat(filepath.Join(root, "launched")); !os.IsNotExist(err) {
				t.Fatal("started before grant")
			}
			if h := e.Admission.HostLoad; h == nil || h.Load5 != saturatedLoad() || h.ReleaseBelow != saturatedLoad() || h.PollIntervalMS != 250 {
				t.Fatalf("load gate: %+v", h)
			}
			if calls == 2 {
				reader := delegateFixture{journal: c.journalPath}
				if code, status := reader.command(t, "", "status", id.String()); code != 0 || !strings.Contains(status, `"host_load":{"load5":`) {
					t.Fatalf("queued status %d: %s", code, status)
				}
				if code, out := reader.command(t, "", "await", id.String(), "--timeout", "20ms"); code != 9 ||
					!strings.Contains(out, `"diagnostic_code":"admission_wait"`) || !strings.Contains(out, `"release_below":`) || !strings.Contains(out, `"poll_interval_ms":250`) {
					t.Fatalf("queued await %d: %s", code, out)
				}
				return saturatedLoad()
			}
			return saturatedLoad() - 0.01
		}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		problem := a.runNative(ctx, output.Renderer{Writer: &bytes.Buffer{}, Mode: output.JSON}, c, argv)
		cancel()
		if problem != nil {
			t.Fatal(problem)
		}
		j, problem := a.openRead(c)
		if problem != nil {
			t.Fatal(problem)
		}
		e, err := j.GetExecution(context.Background(), id)
		j.Close()
		if err != nil || e.State != model.StateCompleted {
			t.Fatalf("result %s %v", e.State, err)
		}
		if keep {
			if e.KeepLocalReason != "live account check" || e.Admission != nil {
				t.Fatalf("override %+v", e)
			}
		} else if calls < 3 || e.Admission == nil || e.Admission.Phase != "granted" || e.Admission.HostLoad != nil || e.DeadlineAt.Sub(*e.Admission.GrantedAt) != 2*time.Second {
			t.Fatalf("grant %+v", e)
		}
	}
}

func TestHostLoadRunReplayAndRestrictions(t *testing.T) {
	f, repo := loadFixture(t)
	var out, stderr bytes.Buffer
	a := testApp(&out, &stderr)
	a.load5 = saturatedLoad
	invoke := func() {
		t.Helper()
		out.Reset()
		a.stdin = strings.NewReader("portable task")
		code := a.run(context.Background(), []string{"--config", f.config, "--journal", f.journal, "run", "--cwd", repo, "--idempotency-key", "portable-run", "--state", "code_only", "--prompt-stdin", "--adapter", "claude", "--", "missing-claude", "-p"})
		if code != 0 || !strings.Contains(out.String(), "codex-cloud") {
			t.Fatalf("run exit %d %.600s", code, out.String())
		}
	}
	invoke()
	a.load5 = func() float64 { return 0 }
	invoke()
	if n := strings.Count(string(mustRead(t, f.count)), "launch"); n != 1 {
		t.Fatalf("replay launched %d times", n)
	}
	for _, state := range []string{"prod_ro", "macos_xcode", "desktop_e2e", "gcloud", "gh", "local_dirty", ""} {
		if rawLoadEligible(runOptions{adapter: "claude", argv: []string{"claude"}, state: state}) || portableWork(state, "code_only") && state != "" {
			t.Fatalf("unsafe state or work %q", state)
		}
	}
	for _, exe := range []string{"/usr/bin/gh", "gcloud"} {
		if rawLoadEligible(runOptions{adapter: "claude", argv: []string{exe}, state: "code_only"}) {
			t.Fatalf("live executable %s", exe)
		}
	}
}

func TestHostLoadDelegateKeepLocal(t *testing.T) {
	f := newDelegateFixture(t, delegateSuccessScript)
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	a.load5 = saturatedLoad
	a.stdin = strings.NewReader("local task")
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	code := a.run(ctx, []string{"--config", f.config, "--journal", f.journal, "delegate", "--cwd", f.root, "--request-file", f.request, "--prompt-stdin", "--keep-local", "local checkout", "--wait"})
	if code != 0 {
		t.Fatalf("delegate %d %.600s", code, stdout.String())
	}
	id, err := fanoutExecutionID(resultID(t, stdout.String()))
	if err != nil {
		t.Fatal(err)
	}
	j, problem := a.openRead(common{journalPath: f.journal})
	if problem != nil {
		t.Fatal(problem)
	}
	defer j.Close()
	e, err := j.GetExecution(ctx, id)
	if err != nil || e.KeepLocalReason != "local checkout" || e.Admission != nil || e.State != model.StateCompleted {
		t.Fatalf("delegate override %q %v %v", e.KeepLocalReason, e.State, err)
	}
}

func TestHostLoadDetachedReservation(t *testing.T) {
	f := newDelegateFixture(t, delegateSuccessScript)
	a := testApp(&bytes.Buffer{}, &bytes.Buffer{})
	a.load5 = saturatedLoad
	a.stdin = strings.NewReader("local task")
	inspected := false
	a.startDetachedWorker = func(*exec.Cmd) error {
		j, problem := a.openRead(common{journalPath: f.journal})
		if problem != nil {
			t.Fatal(problem)
		}
		defer j.Close()
		rows, err := j.ListExecutions(context.Background(), true)
		if err != nil || len(rows) != 1 || !rows[0].ProviderQueued() || rows[0].Admission.Bucket != hostLoadBucket || rows[0].Admission.HostLoad == nil || rows[0].DeadlineAt != nil || rows[0].Launch != nil {
			t.Fatalf("expected one queued reservation, got %d, err %v", len(rows), err)
		}
		inspected = true
		return errors.New("stop before starting fixture worker")
	}
	code := a.run(context.Background(), []string{"--config", f.config, "--journal", f.journal, "delegate", "--cwd", f.root, "--request-file", f.request, "--prompt-stdin", "--detach", "--timeout", "30s"})
	if code == 0 || !inspected {
		t.Fatalf("reservation inspected %t, exit %d", inspected, code)
	}
	if _, err := os.Stat(f.count); !os.IsNotExist(err) {
		t.Fatal("launched during reservation")
	}
}
