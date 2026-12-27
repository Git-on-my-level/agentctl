//go:build !windows

package anxrun

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestReview4ANXExitTerminatesDescendants(t *testing.T) {
	for _, code := range []string{"0", "7"} {
		for _, pipes := range []string{"closed", "inherited"} {
			t.Run(code+"/"+pipes, func(t *testing.T) {
				root := t.TempDir()
				t.Setenv("AGENTCTL_ANX_EXIT_FIXTURE", root)
				path := filepath.Join(root, "anx")
				script := `#!/usr/bin/env python3
import fcntl,os,pathlib,subprocess,sys,time
root=pathlib.Path(os.environ['AGENTCTL_ANX_EXIT_FIXTURE'])
if '--child' in sys.argv:
 with (root/'lock').open('w') as lock:
  fcntl.flock(lock, fcntl.LOCK_EX)
  (root/'ready').touch()
  deadline=time.monotonic()+30
  while (root/'ready').exists() and time.monotonic()<deadline: time.sleep(.01)
else:
 kwargs={} if sys.argv[2]=='inherited' else {'stdout':subprocess.DEVNULL,'stderr':subprocess.DEVNULL}
 child=subprocess.Popen([sys.executable,__file__,'--child'],**kwargs)
 while not (root/'ready').exists():
  if child.poll() is not None: sys.exit(1)
  time.sleep(.01)
 sys.exit(int(sys.argv[1]))
`
				if err := os.WriteFile(path, []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				_, err := runAnxProcess(ctx, []string{path, code, pipes}, nil)
				if ctx.Err() != nil {
					t.Fatal("exit cleanup exceeded pipe deadline")
				}
				if code == "0" && pipes == "closed" && err != nil {
					t.Fatal(err)
				}
				if code == "7" && err == nil {
					t.Fatal("error exit lost")
				}
				if _, err := os.Stat(filepath.Join(root, "ready")); err != nil {
					t.Fatal("child never started:", err)
				}
				// SIGKILL may still be in flight when Run returns. The kernel
				// releases the child's lock at exit, even if it is not yet reaped.
				lock, err := os.Open(filepath.Join(root, "lock"))
				if err != nil {
					t.Fatal(err)
				}
				defer lock.Close()
				for {
					err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
					if err == nil {
						break
					}
					if !errors.Is(err, unix.EWOULDBLOCK) {
						t.Fatal(err)
					}
					select {
					case <-ctx.Done():
						t.Fatal("descendant survived parent exit")
					case <-time.After(10 * time.Millisecond):
					}
				}
			})
		}
	}
}
