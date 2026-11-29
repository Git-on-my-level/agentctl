package adapter

import (
	"context"
	"os"
	"path/filepath"
	"testing"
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
