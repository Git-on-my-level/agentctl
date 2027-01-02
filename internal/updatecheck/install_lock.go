package updatecheck

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

const (
	installLockName = "install.lock"
	installLockPoll = 20 * time.Millisecond
	// Owners hold the lock only while they check their own executable, so the
	// updater never waits this long unless a process is stopped holding it.
	installLockWait = 10 * time.Second
)

// errInstallLockBusy reports that the other side held the lock for the whole wait.
var errInstallLockBusy = errors.New("agentctl install lock is busy")

// installLockPath is beside the update state, so it is shared by every journal.
func installLockPath(statePath string) string {
	return filepath.Join(filepath.Dir(statePath), installLockName)
}

// lockInstall takes the exclusive side. The file is permanent: unlinking it
// would let an owner lock a different inode. Close-on-exec keeps the
// installer's children from holding the lock after the updater exits.
func lockInstall(ctx context.Context, statePath string, wait time.Duration) (func(), error) {
	path := installLockPath(statePath)
	if err := ensurePrivateRoot(filepath.Dir(path)); err != nil {
		return nil, err
	}
	file, err := openInstallLock(path, unix.O_CREAT|unix.O_RDWR)
	if err != nil {
		return nil, err
	}
	if err := flockWait(ctx, file, unix.LOCK_EX, wait); err != nil {
		file.Close()
		return nil, err
	}
	return func() { _ = file.Close() }, nil
}

// OwnerBarrier runs check while no update can be between its final owner count
// and the end of its install. An owner must call it before it reads stdin or
// writes anything. Ordering makes the guard sound without holding the lock for
// the owner's lifetime: an owner that passes first is already in the process
// table the updater scans, and one that arrives later waits for the install.
//
// It never writes. A missing lock file means no updater has reached its count,
// so that count will see this process. An unusable file also passes: the
// updater refuses to install when it cannot take the same lock. The result
// reports that an updater still held the lock after wait; check has then run
// without it.
func OwnerBarrier(ctx context.Context, statePath string, wait time.Duration, check func()) (updating bool) {
	file, err := openInstallLock(installLockPath(statePath), unix.O_RDONLY)
	if err != nil {
		check()
		return false
	}
	defer file.Close()
	err = flockWait(ctx, file, unix.LOCK_SH, wait)
	check()
	return errors.Is(err, errInstallLockBusy)
}

func openInstallLock(path string, flags int) (*os.File, error) {
	fd, err := unix.Open(path, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	file := os.NewFile(uintptr(fd), path)
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		file.Close()
		return nil, errors.New("install lock is not a private regular file")
	}
	return file, nil
}

// flockWait polls so that the wait is bounded and cancellable.
func flockWait(ctx context.Context, file *os.File, how int, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		err := unix.Flock(int(file.Fd()), how|unix.LOCK_NB)
		if err == nil {
			return nil
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			return err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return errInstallLockBusy
		}
		timer := time.NewTimer(min(installLockPoll, remaining))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
