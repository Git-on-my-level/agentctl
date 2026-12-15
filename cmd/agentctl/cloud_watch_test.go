package main

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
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
		if time.Since(start) != time.Second || result.WatchState != watchStallTimeout || result.StallReason != "no_first_push" || len(result.Events) != 0 || result.Correlation != "" {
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
