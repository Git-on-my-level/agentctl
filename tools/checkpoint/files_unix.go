//go:build darwin || linux || freebsd || openbsd || netbsd || dragonfly

package main

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// Lock the directory inode, never the packet inode replaced by rename.
// The kernel releases the advisory lock even after abrupt process exit.
func privateDir(path string, write bool) (*os.File, error) {
	d, err := os.OpenFile(path, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	if !private(d, 0700) {
		d.Close()
		return nil, unsafeFile
	}
	if write {
		for {
			err = unix.Flock(int(d.Fd()), unix.LOCK_EX|unix.LOCK_NB)
			if !errors.Is(err, unix.EINTR) {
				break
			}
		}
		if err != nil {
			d.Close()
			return nil, unsafeFile
		}
	}
	return d, nil
}

func private(f *os.File, mode uint32) bool {
	var st unix.Stat_t
	return unix.Fstat(int(f.Fd()), &st) == nil && int(st.Uid) == os.Geteuid() && uint32(st.Mode)&07777 == mode
}

func readFile(path string, limit int64, packet bool) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || packet && !private(f, 0600) {
		return nil, unsafeFile
	}
	return bounded(f, limit)
}

func replace(dir *os.File, path string, data []byte) error {
	f, err := os.CreateTemp(dir.Name(), ".checkpoint-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(0600); err == nil {
		if _, err = f.Write(data); err == nil {
			err = f.Sync()
		}
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	return dir.Sync()
}
