//go:build darwin || linux

package store

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

type unixCompactLocker struct{}

var platformCompactLocker compactLocker = unixCompactLocker{}

// lock takes the same kernel flock every agentctl binary takes through bbolt,
// polling at the 1-4 ms pace configureOpenLock uses. A cancelled ctx ends the
// wait before the deadline.
func (unixCompactLocker) lock(ctx context.Context, f *os.File, exclusive bool, wait time.Duration) error {
	how := unix.LOCK_SH
	if exclusive {
		how = unix.LOCK_EX
	}
	deadline := time.Now().Add(wait)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := unix.Flock(int(f.Fd()), how|unix.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EINTR) {
			return err
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("%w: journal lock not acquired within %s", ErrBusy, wait)
		}
		timer := time.NewTimer(min(time.Duration(1+rand.IntN(4))*time.Millisecond, time.Until(deadline)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (unixCompactLocker) unlock(f *os.File) error {
	return unix.Flock(int(f.Fd()), unix.LOCK_UN)
}
