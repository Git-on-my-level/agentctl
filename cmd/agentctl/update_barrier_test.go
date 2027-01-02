//go:build darwin || linux

package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestStartsOwner(t *testing.T) {
	for _, tt := range []struct {
		args string
		want bool
	}{
		{"delegate --request-file r.json --prompt-stdin", true},
		{"delegate --plan --request-file r.json", false},
		{"delegate --help", false},
		{"run -- /bin/echo --plan", true},
		{"run --plan -- /bin/echo", false},
		{"dispatch --title --plan --route x", true},
		{"_delegate-worker", true},
		{"status exec-a", false},
		{"update now", false},
	} {
		if got := startsOwner(strings.Fields(tt.args)); got != tt.want {
			t.Errorf("startsOwner(%q)=%t want %t", tt.args, got, tt.want)
		}
	}
}

// holdInstallLock takes the updater's side of the lock under a state home.
func holdInstallLock(t *testing.T, stateHome string) *os.File {
	t.Helper()
	dir := filepath.Join(stateHome, "agentctl")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(filepath.Join(dir, "install.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	return lock
}

func TestOwnerReportsStartDuringUpdate(t *testing.T) {
	stateHome := testutil.TempDir(t)
	holdInstallLock(t, stateHome)
	run := func(args ...string) string {
		var stdout, stderr bytes.Buffer
		a := testApp(&stdout, &stderr)
		a.ownerBarrierWait = 20 * time.Millisecond
		a.getenv = func(key string) string {
			if key == "XDG_STATE_HOME" {
				return stateHome
			}
			return ""
		}
		argv := append([]string{"--journal", filepath.Join(testutil.TempDir(t), "state", "journal.db"), "run"}, args...)
		if code := a.run(context.Background(), argv); code != 0 {
			t.Fatalf("code=%d %s", code, stdout.String())
		}
		return stdout.String()
	}
	if out := run("--allow-missing-result", "--", "/bin/echo", "done"); !strings.Contains(out, `"started_during_update"`) {
		t.Fatalf("owner did not record the update: %s", out)
	}
	if out := run("--plan", "--allow-missing-result", "--", "/bin/echo", "done"); strings.Contains(out, "started_during_update") {
		t.Fatalf("plan waited on the install lock: %s", out)
	}
}

// A real owner process blocked by an update must continue as the installed
// release, with its pid, arguments and unread stdin intact.
func TestOwnerRestartsOnReplacedExecutable(t *testing.T) {
	root := testutil.TempDir(t)
	binary := filepath.Join(root, "agentctl")
	if out, err := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	original, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	replacement := "#!/bin/sh\nprintf 'replacement pid=%s args=%s stdin=' \"$$\" \"$*\"\ncat\n"
	for _, args := range [][]string{{"run", "--prompt-stdin", "--", "/bin/echo"}, {"_delegate-worker"}} {
		t.Run(args[0], func(t *testing.T) {
			if err := os.WriteFile(binary+".old", original, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(binary+".old", binary); err != nil {
				t.Fatal(err)
			}
			stateHome := testutil.TempDir(t)
			lock := holdInstallLock(t, stateHome)
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, binary, args...)
			command.Env = append(os.Environ(), "XDG_STATE_HOME="+stateHome, "AGENTCTL_UPDATE_MODE=off")
			command.Stdin = strings.NewReader("task bytes")
			var out bytes.Buffer
			command.Stdout, command.Stderr = &out, &out
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			exited := make(chan error, 1)
			go func() { exited <- command.Wait() }()
			select {
			case err := <-exited:
				t.Fatalf("owner did not wait for the update: %v %s", err, out.String())
			case <-time.After(500 * time.Millisecond):
			}
			if err := os.WriteFile(binary+".new", []byte(replacement), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(binary+".new", binary); err != nil {
				t.Fatal(err)
			}
			if err := lock.Close(); err != nil {
				t.Fatal(err)
			}
			if err := <-exited; err != nil {
				t.Fatalf("%v %s", err, out.String())
			}
			want := "replacement pid=" + strconv.Itoa(command.Process.Pid) + " args=" + strings.Join(args, " ") + " stdin=task bytes"
			if out.String() != want {
				t.Fatalf("got %q want %q", out.String(), want)
			}
		})
	}
}
