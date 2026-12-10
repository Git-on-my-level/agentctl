package store

import "golang.org/x/sys/unix"

func (unixCompactLocker) clone(src, dst string) error {
	return unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW)
}
