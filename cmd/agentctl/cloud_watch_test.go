package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/model"
)

func TestRemoteWatchClampsPollToDeadline(t *testing.T) {
	for _, tc := range []struct {
		reason  string
		timeout time.Duration
	}{
		{"no_first_push", 3 * time.Second},
		{"no_progress", 7 * time.Second},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				const ref = "refs/heads/claude/fix"
				w := remoteWatcher{
					inferable: true,
					commits:   map[string]remoteCommit{"wip": {SHA: "wip"}, "late": {SHA: "late", Status: "done"}},
					list: func(ctx context.Context, cwd string) (map[string]string, error) {
						if time.Since(start) >= tc.timeout {
							return map[string]string{ref: "late"}, nil
						}
						if tc.reason == "no_progress" {
							return map[string]string{ref: "wip"}, nil
						}
						return nil, nil
					},
				}
				var result remoteWatchResult
				opts := remoteWatchOptions{pollInterval: 30 * time.Second, firstPushTimeout: 3 * time.Second, stallTimeout: 7 * time.Second, until: "done"}
				if err := w.watchRemote(t.Context(), opts, &result); err != nil {
					t.Fatal(err)
				}
				if elapsed := time.Since(start); elapsed != tc.timeout || result.Polls != 1 || result.WatchState != watchStallTimeout || result.StallReason != tc.reason {
					t.Fatalf("elapsed %v, result %+v", elapsed, result)
				}
			})
		})
	}
}

func TestRemoteWatchRejectsLateInspection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		w := remoteWatcher{
			inferable: true,
			commits:   map[string]remoteCommit{},
			list: func(context.Context, string) (map[string]string, error) {
				return map[string]string{"refs/heads/claude/fix": "late"}, nil
			},
			inspect: func(ctx context.Context, cwd, ref, sha string) (remoteCommit, error) {
				if deadline, ok := ctx.Deadline(); !ok || !deadline.Equal(start.Add(time.Second)) {
					t.Fatalf("inspection deadline = %v", deadline)
				}
				<-ctx.Done()
				return remoteCommit{Status: "done"}, nil
			},
		}
		var result remoteWatchResult
		opts := remoteWatchOptions{pollInterval: time.Minute, firstPushTimeout: time.Second, until: "done"}
		if err := w.watchRemote(t.Context(), opts, &result); err != nil {
			t.Fatal(err)
		}
		if time.Since(start) != time.Second || result.WatchState != watchStallTimeout || result.StallReason != "no_first_push" || result.RemoteErrors != 1 || len(result.Events) != 0 || result.Correlation != "" {
			t.Fatalf("accepted late inspection: %+v", result)
		}
	})
}

// A status trailer counts when the tip carries this run's tag or no run tag:
// only this session pushes to a correlated branch. Another run's tag never ends it.
func TestRemoteWatchStatusHonorsOnlyThisRunOrUntaggedTips(t *testing.T) {
	for _, tc := range []struct {
		correlation, run, want string
	}{
		{correlationTrailer, "", watchDone},
		{correlationTrailer, "deadbeef", watchCommitUpdate},
		{correlationTrailer, "abc12345", watchDone},
		{correlationInferredSingle, "", watchDone},
	} {
		w := remoteWatcher{tag: "abc12345", correlation: tc.correlation}
		event := w.event(watchCommitUpdate, remoteCommit{Run: tc.run, Status: "done"})
		if event.WatchState != tc.want {
			t.Errorf("%s run %q: state %s, want %s", tc.correlation, tc.run, event.WatchState, tc.want)
		}
	}
}

// A fetch that returns a tip other than the listed SHA is not attributed to
// the listed SHA; the next poll reads the new tip under its own SHA.
func TestRemoteWatchRefusesAMovedTip(t *testing.T) {
	w := remoteWatcher{commits: map[string]remoteCommit{}, inspect: func(context.Context, string, string, string) (remoteCommit, error) {
		return remoteCommit{SHA: "newer", Status: "done"}, nil
	}}
	if commit, ok := w.commit(t.Context(), "refs/heads/claude/fix", "listed"); ok {
		t.Fatalf("moved tip attributed to the listed SHA: %+v", commit)
	}
}

// Only commit messages are fetched: BasedHardware/omi's files are over a
// gigabyte, so a full fetch timed out and a finished session looked stalled.
func TestInspectRemoteCommitFetchesNoFiles(t *testing.T) {
	origin, checkout := t.TempDir(), t.TempDir()
	fixtureGit(t, origin, "init", "--quiet", "-b", "claude/fix")
	fixtureGit(t, origin, "config", "uploadpack.allowFilter", "true")
	if err := os.WriteFile(filepath.Join(origin, "big"), []byte("contents"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, origin, "add", "big")
	fixtureGit(t, origin, "commit", "--quiet", "-m", "Fix", "-m", "Agentctl-Run: abc12345\nAgentctl-Status: done")
	sha, blob := fixtureGit(t, origin, "rev-parse", "HEAD"), fixtureGit(t, origin, "rev-parse", "HEAD:big")
	fixtureGit(t, checkout, "init", "--quiet")
	fixtureGit(t, checkout, "remote", "add", "origin", "file://"+origin)
	// Without the file's object, any fetch that asks for files fails.
	if err := os.Remove(filepath.Join(origin, ".git", "objects", blob[:2], blob[2:])); err != nil {
		t.Fatal(err)
	}
	commit, err := inspectRemoteCommit(t.Context(), checkout, "refs/heads/claude/fix", sha)
	if err != nil || commit.SHA != sha || commit.Status != "done" || !commit.Runs["abc12345"] {
		t.Fatalf("commit %+v, err %v", commit, err)
	}
}

func TestRemoteWatchPollPreservesMatchedCommitAcrossCacheEviction(t *testing.T) {
	commits := make(map[string]remoteCommit, 4*maxWatchRefs+1)
	for i := range 4*maxWatchRefs + 1 {
		commits[string(rune(0x1000+i))] = remoteCommit{SHA: "pad"}
	}
	w := remoteWatcher{
		tag:       "run12345",
		inferable: true,
		baseline:  map[string]string{},
		commits:   commits,
		list: func(context.Context, string) (map[string]string, error) {
			return map[string]string{
				"refs/heads/claude/a": "sha-a",
				"refs/heads/claude/b": "sha-b",
			}, nil
		},
		inspect: func(_ context.Context, _, _, sha string) (remoteCommit, error) {
			if sha == "sha-a" {
				return remoteCommit{SHA: "sha-a", Subject: "Done work", Run: "run12345", Status: "done", Runs: map[string]bool{"run12345": true}}, nil
			}
			// Second inspection hits len(w.commits) > 4*maxWatchRefs and clears w.commits.
			return remoteCommit{SHA: "sha-b", Subject: "Other branch", Runs: map[string]bool{}}, nil
		},
	}
	ev, err := w.poll(t.Context())
	if err != nil || ev == nil {
		t.Fatalf("ev=%+v err=%v", ev, err)
	}
	if ev.WatchState != watchDone || ev.CommitSubject != "Done work" || ev.AgentctlStatus != "done" {
		t.Fatalf("ev lost matched commit fields after cache eviction: %+v", ev)
	}
}

func TestCloudActionsIgnoreEmptyNativePlanRecipe(t *testing.T) {
	emptyPlan := &model.DelegationNativePlan{}
	binding := &model.DelegationBinding{NativePlan: emptyPlan}
	exec := model.Execution{
		Adapter:    "claude-cloud",
		Delegation: binding,
	}
	if got := claudeCloudActions(binding, &model.CloudReceipt{SessionID: "session_abc"}, "exec_1"); len(got) != 2 {
		t.Fatalf("claudeCloudActions = %+v", got)
	}
	if got := remoteWatchActions(exec, remoteWatchResult{WatchState: watchDone, SessionID: "session_abc"}, "", ""); len(got) != 1 {
		t.Fatalf("remoteWatchActions = %+v", got)
	}
}

func TestWriteScratchWatchRemoteConfigEnforces0600AndRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config")
	if err := os.WriteFile(cfg, []byte("[core]\n\trepositoryformatversion = 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cfg, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeScratchWatchRemoteConfig(cfg, "https://user:secret@example.test/org/repo.git", "ssh -i /tmp/key"); err != nil {
		t.Fatalf("writeScratchWatchRemoteConfig: %v", err)
	}
	info, err := os.Lstat(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("scratch config mode = %#o, want 0600", info.Mode().Perm())
	}

	link := filepath.Join(dir, "config-link")
	if err := os.Symlink(cfg, link); err != nil {
		t.Fatal(err)
	}
	if err := writeScratchWatchRemoteConfig(link, "https://example.test/org/repo.git", ""); err == nil {
		t.Fatal("writeScratchWatchRemoteConfig followed symlink")
	}
}

func TestRemoteWatchUpgradesInferredCorrelationOnSameBranch(t *testing.T) {
	pollNum := 0
	const ref = "refs/heads/antigravity/agentctl-abc12345"
	w := remoteWatcher{
		tag:       "abc12345",
		inferable: true,
		baseline:  map[string]string{},
		commits:   map[string]remoteCommit{},
		list: func(context.Context, string) (map[string]string, error) {
			pollNum++
			if pollNum == 1 {
				return map[string]string{ref: "sha-1"}, nil
			}
			return map[string]string{ref: "sha-2"}, nil
		},
		inspect: func(_ context.Context, _, _, sha string) (remoteCommit, error) {
			if sha == "sha-1" {
				return remoteCommit{SHA: "sha-1", Subject: "Initial WIP", Runs: map[string]bool{}}, nil
			}
			return remoteCommit{SHA: "sha-2", Subject: "Finished", Run: "abc12345", Status: "done", Runs: map[string]bool{"abc12345": true}}, nil
		},
	}
	ev1, err := w.poll(t.Context())
	if err != nil || ev1 == nil || w.correlation != correlationInferredSingle {
		t.Fatalf("poll 1: ev=%+v corr=%q err=%v", ev1, w.correlation, err)
	}
	ev2, err := w.poll(t.Context())
	if err != nil || ev2 == nil || ev2.WatchState != watchDone || w.correlation != correlationTrailer {
		t.Fatalf("poll 2 should upgrade correlation to trailer: ev=%+v corr=%q err=%v", ev2, w.correlation, err)
	}
}
