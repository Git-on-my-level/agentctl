//go:build darwin || linux

package store

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/testutil"
	"go.etcd.io/bbolt"
	"golang.org/x/sys/unix"
)

func TestOpenLockInteroperatesWithLegacyBoltAndSnapshots(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "state", "journal.db")
	journal, err := Open(path, Options{LockTimeout: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { journal.Close() })
	// Snapshot must not try to lock a second descriptor against its own DB.
	err = journal.db.View(func(tx *bbolt.Tx) error { _, err := tx.WriteTo(io.Discard); return err })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bbolt.Open(path, 0600, &bbolt.Options{Timeout: time.Millisecond}); !errors.Is(err, bbolt.ErrTimeout) {
		t.Fatalf("legacy writer bypassed new lock: %v", err)
	}
	journal.Close()
	legacy, err := bbolt.Open(path, 0600, &bbolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { legacy.Close() })
	if _, err := Open(path, Options{ReadOnly: true, LockTimeout: 10 * time.Millisecond}); !errors.Is(err, ErrBusy) {
		t.Fatalf("new reader bypassed legacy writer: %v", err)
	}
	legacy.Close()
	reader, err := Open(path, Options{ReadOnly: true, LockTimeout: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	other, err := bbolt.Open(path, 0600, &bbolt.Options{ReadOnly: true, Timeout: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	other.Close()
}

func TestOpenLockAcquiresDuringShortReleaseWindow(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "journal.db")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	options := &bbolt.Options{Timeout: 40 * time.Millisecond}
	configureOpenLock(options)
	go func() {
		f, err := options.OpenFile(path, os.O_RDWR, 0600)
		if f != nil {
			f.Close()
		}
		done <- err
	}()
	// This release falls inside one old 50ms poll interval. The caller's
	// timeout is shorter than that interval, but still covers the release.
	time.Sleep(10 * time.Millisecond)
	if err := unix.Flock(int(file.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("missed release inside lock timeout: %v", err)
	}
}

func TestJournalFilePolicy(t *testing.T) {
	root := testutil.TempDir(t)
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "file")
	if err := os.WriteFile(target, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(target, alias); err != nil {
		t.Fatal(err)
	}
	opts := &bbolt.Options{ReadOnly: true, Timeout: time.Second}
	configureOpenLock(opts)
	if f, err := opts.OpenFile(alias, os.O_RDONLY, 0); err == nil {
		f.Close()
		t.Error("accepted file alias")
	}
	dir := filepath.Join(root, "dir")
	if err := os.Symlink(root, dir); err != nil {
		t.Fatal(err)
	}
	if err := verifyOwnerDirectory(dir); !errors.Is(err, ErrPermission) {
		t.Errorf("directory alias: %v", err)
	}
}

func TestStateDirectoryPolicy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    os.FileMode
		allowed bool
	}{
		{"shared", 0777, false}, {"group", 0775, false}, {"private-home", 0775, true}, {"owner", 0700, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := testutil.TempDir(t)
			if tc.name == "private-home" {
				t.Setenv("HOME", root)
				if err := os.Chmod(root, 0750); err != nil {
					t.Fatal(err)
				}
			}
			parent := filepath.Join(root, ".local", "state")
			if err := os.MkdirAll(parent, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(parent, tc.mode); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(parent, "app", "journal.db")
			j, err := Open(path, Options{})
			if j != nil {
				j.Close()
			}
			if tc.allowed {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, ErrPermission) {
				t.Fatalf("expected permission refusal, got %v", err)
			}
			if _, err := os.Lstat(filepath.Dir(path)); !os.IsNotExist(err) {
				t.Fatal("created directory")
			}
		})
	}
}
