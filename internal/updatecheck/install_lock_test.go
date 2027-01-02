package updatecheck

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/testutil"
)

// guardedUpdate prepares an update to a release that does not share the
// journal. Its installer announces itself and waits for the release file.
func guardedUpdate(t *testing.T) (options ApplyOptions, newBinary []byte, installing, release string) {
	t.Helper()
	prefix, signals := testutil.TempDir(t), testutil.TempDir(t)
	executable := filepath.Join(prefix, "bin", "agentctl")
	writeManagedInstall(t, prefix, executable, []byte("#!/bin/sh\nexit 0\n"))
	installing, release = filepath.Join(signals, "installing"), filepath.Join(signals, "release")
	newBinary = []byte("#!/bin/sh\nset -eu\nif [ \"${1:-}\" = _install-self ]; then\n  : > '" + installing + "'\n  while [ ! -e '" + release + "' ]; do sleep 0.01; done\n" +
		"  cp \"$0\" \"$3/bin/$5.new\"\n  chmod 700 \"$3/bin/$5.new\"\n  mv -f \"$3/bin/$5.new\" \"$3/bin/$5\"\n  exit 0\nfi\necho '{\"journal_compat_epoch\":8}'\n")
	archiveName := fmt.Sprintf("agentctl_v0.3.4_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
	archive := releaseArchive(t, strings.TrimSuffix(archiveName, ".tar.gz"), newBinary)
	digest := sha256.Sum256(archive)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/latest":
			_ = json.NewEncoder(w).Encode(map[string]string{"tag_name": "v0.3.4"})
		case strings.HasSuffix(r.URL.Path, "/SHA256SUMS"):
			fmt.Fprintf(w, "%s  %s\n", hex.EncodeToString(digest[:]), archiveName)
		default:
			_, _ = w.Write(archive)
		}
	}))
	t.Cleanup(server.Close)
	statePath := filepath.Join(testutil.TempDir(t), "state", "update-state.json")
	return ApplyOptions{Check: Options{CurrentVersion: "v0.3.3", StatePath: statePath, Endpoint: server.URL + "/latest", Client: server.Client(), Getenv: func(string) string { return "" }},
		Executable: executable, ReleaseBaseURL: server.URL, Client: server.Client(), JournalCompatEpoch: 7, VerifySignature: noopVerifySignature}, newBinary, installing, release
}

// The #111 race: an owner that starts after the final count must not get past
// startup until the binary is replaced.
func TestOwnerStartingDuringInstallWaitsForReplacement(t *testing.T) {
	options, newBinary, installing, release := guardedUpdate(t)
	statePath := options.Check.StatePath
	counted := false
	options.OwnerIDs = func() ([]string, error) {
		counted = true
		if !OwnerBarrier(context.Background(), statePath, 0, func() {}) {
			t.Error("final owner count ran without the install lock")
		}
		return nil, nil
	}
	applied := make(chan error, 1)
	go func() {
		_, err := Apply(context.Background(), options)
		applied <- err
	}()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(installing); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("installer did not start")
		}
	}
	type start struct {
		updating bool
		seen     []byte
	}
	started := make(chan start, 1)
	go func() {
		var s start
		s.updating = OwnerBarrier(context.Background(), statePath, 20*time.Second, func() { s.seen, _ = os.ReadFile(options.Executable) })
		started <- s
	}()
	select {
	case <-started:
		t.Error("owner started during the installer's preflight")
	case <-time.After(100 * time.Millisecond):
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-applied; err != nil || !counted {
		t.Fatalf("apply err=%v counted=%t", err, counted)
	}
	if s := <-started; s.updating || !bytes.Equal(s.seen, newBinary) {
		t.Fatalf("owner passed with updating=%t executable=%q", s.updating, s.seen)
	}
}

func TestDeferredUpdateReleasesInstallLock(t *testing.T) {
	options, _, installing, _ := guardedUpdate(t)
	options.OwnerIDs = func() ([]string, error) { return []string{"pid:101"}, nil }
	var failure *ApplyError
	if _, err := Apply(context.Background(), options); !errors.As(err, &failure) || failure.Code != "live_owners_deferred" {
		t.Fatalf("err=%v", err)
	}
	if _, err := os.Stat(installing); err == nil {
		t.Fatal("installer ran beside a live owner")
	}
	if OwnerBarrier(context.Background(), options.Check.StatePath, 0, func() {}) {
		t.Fatal("deferred update kept the install lock")
	}
}

func TestUnusableInstallLockStopsUpdateNotOwners(t *testing.T) {
	options, _, installing, _ := guardedUpdate(t)
	options.OwnerIDs = func() ([]string, error) { return nil, nil }
	statePath := options.Check.StatePath
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(testutil.TempDir(t), "target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, installLockPath(statePath)); err != nil {
		t.Fatal(err)
	}
	var failure *ApplyError
	if _, err := Apply(context.Background(), options); !errors.As(err, &failure) || failure.Code != "install_lock_failed" || !failure.Retryable {
		t.Fatalf("err=%v", err)
	}
	if _, err := os.Stat(installing); err == nil {
		t.Fatal("installer ran without the install lock")
	}
	checked := false
	if OwnerBarrier(context.Background(), statePath, time.Minute, func() { checked = true }) || !checked {
		t.Fatal("unusable lock blocked an owner")
	}
}

func TestOwnerBarrierIsReadOnlyBoundedAndCancellable(t *testing.T) {
	statePath := filepath.Join(testutil.TempDir(t), "state", "update-state.json")
	if OwnerBarrier(context.Background(), statePath, time.Minute, func() {}) {
		t.Fatal("missing lock reported an update")
	}
	if _, err := os.Stat(filepath.Dir(statePath)); !os.IsNotExist(err) {
		t.Fatalf("barrier created state: %v", err)
	}
	unlock, err := lockInstall(context.Background(), statePath, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockInstall(context.Background(), statePath, 30*time.Millisecond); !errors.Is(err, errInstallLockBusy) {
		t.Fatalf("second updater: %v", err)
	}
	if !OwnerBarrier(context.Background(), statePath, 30*time.Millisecond, func() {}) {
		t.Fatal("timed out barrier did not report the update")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	begun := time.Now()
	OwnerBarrier(ctx, statePath, time.Minute, func() {})
	if time.Since(begun) > 10*time.Second {
		t.Fatal("cancelled barrier kept waiting")
	}
	unlock()
	if OwnerBarrier(context.Background(), statePath, 0, func() {}) {
		t.Fatal("lock survived release")
	}
}

// Many owners start while updates repeatedly count and replace. No owner may
// run on a generation that was replaced while it was live.
func TestConcurrentOwnersNeverRunOnReplacedBinary(t *testing.T) {
	statePath := filepath.Join(testutil.TempDir(t), "state", "update-state.json")
	var live, generation, replaced atomic.Int64
	var owners sync.WaitGroup
	done := make(chan struct{})
	for range 8 {
		owners.Add(1)
		go func() {
			defer owners.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				image := generation.Load()
				live.Add(1) // visible in the process table from exec
				current := int64(-1)
				if OwnerBarrier(context.Background(), statePath, time.Minute, func() { current = generation.Load() }) {
					t.Error("owner gave up waiting")
				}
				if current != image {
					image = current // the owner restarts on the installed release
				}
				time.Sleep(time.Millisecond)
				if now := generation.Load(); now != image {
					t.Errorf("owner on generation %d while %d is installed", image, now)
				}
				live.Add(-1)
				time.Sleep(3 * time.Millisecond)
			}
		}()
	}
	for deadline := time.Now().Add(20 * time.Second); replaced.Load() < 20 && time.Now().Before(deadline); {
		unlock, err := lockInstall(context.Background(), statePath, 10*time.Second)
		if err != nil {
			t.Error(err)
			break
		}
		if live.Load() == 0 {
			time.Sleep(time.Millisecond) // installer preflight
			generation.Add(1)
			replaced.Add(1)
		}
		unlock()
		time.Sleep(time.Millisecond)
	}
	close(done)
	owners.Wait()
	if replaced.Load() == 0 {
		t.Fatal("no update found a window without live owners")
	}
}
