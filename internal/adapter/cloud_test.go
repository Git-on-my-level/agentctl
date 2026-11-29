package adapter

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCloudLaunchReceiptUsesExitStatus(t *testing.T) {
	for _, tc := range []struct{ stdout, exit, id, url string }{
		{"Created task task_fixture", "0", "task_fixture", ""},
		{"https://chatgpt.com/codex/tasks/task_fixture?hidden=true", "0", "task_fixture", "https://chatgpt.com/codex/tasks/task_fixture"},
		{"Created task task_fixture", "4", "task_fixture", ""},
		{"other info about task_fixture", "0", "", ""},
	} {
		t.Run(tc.stdout, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "launcher")
			if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf '%s\\n' '"+tc.stdout+"'\nexit "+tc.exit+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			a, args := NewCodexCloud(), []string{bin, "cloud", "exec", "--env", "fixture", "task"}
			got, err := a.Launch(context.Background(), LaunchRequest{Argv: args})
			if err != nil || got.Result == nil {
				t.Fatalf("launch: %+v %v", got, err)
			}
			id, _ := got.Result.Data["session_id"].(string)
			url, _ := got.Result.Data["session_url"].(string)
			if id != tc.id || url != tc.url || got.Result.Success != (tc.id != "" && tc.exit == "0") || got.Result.Content != "" {
				t.Fatalf("result: %+v", got.Result)
			}
		})
	}
}

func TestCloudResultWaitsForLauncherExitAfterStdoutCloses(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "launcher")
	script := "#!/bin/sh\nprintf '%s\\n' 'Created task task_fixture'\nexec 1>&-\nwhile [ ! -f release ]; do sleep 0.01; done\n"
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a := NewCodexCloud().(*cloudAdapter)
	launch, err := a.Launch(ctx, LaunchRequest{Argv: []string{bin, "cloud", "exec", "--env", "fixture", "task"}, Cwd: dir, StartOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	record := a.recordFor(launch.Session.Ref)
	for {
		record.mu.Lock()
		drained := record.cloudSubmission != nil || record.result != nil
		record.mu.Unlock()
		if drained {
			break
		}
		if err := waitPoll(ctx, time.Millisecond); err != nil {
			t.Fatal("stdout was not drained:", err)
		}
	}
	req := ResultRequest{Ref: launch.Session.Ref}
	if got, err := a.Result(ctx, req); err != nil || got.State != StateRunning || got.Success {
		t.Fatalf("result before launcher exit: %+v, %v", got, err)
	}
	if err := a.Cancel(ctx, CancelRequest{Ref: launch.Session.Ref, Signal: "kill"}); err != nil {
		t.Fatal(err)
	}
	if got, err := a.Result(ctx, req); err != nil || got.State != StateCancelled || got.Success || got.Data["session_id"] != "task_fixture" {
		t.Fatalf("result after cancellation: %+v, %v", got, err)
	}
}
