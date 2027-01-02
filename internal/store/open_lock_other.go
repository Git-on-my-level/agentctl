//go:build !darwin && !linux

package store

import (
	"errors"
	"os"

	"go.etcd.io/bbolt"
)

func configureOpenLock(options *bbolt.Options) {
	options.OpenFile = openNoFollow
}

func openNoFollow(path string, flags int, mode os.FileMode) (*os.File, error) {
	before, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) && flags&os.O_CREATE != 0 {
		return os.OpenFile(path, flags|os.O_EXCL, mode)
	}
	if err != nil {
		return nil, err
	}
	if before.Mode()&os.ModeSymlink != 0 {
		return nil, ErrPermission
	}
	file, err := os.OpenFile(path, flags&^os.O_TRUNC, mode)
	if err != nil {
		return nil, err
	}
	after, err := file.Stat()
	if err != nil || !os.SameFile(before, after) {
		file.Close()
		return nil, ErrPermission
	}
	if flags&os.O_TRUNC != 0 {
		if err := file.Truncate(0); err != nil {
			file.Close()
			return nil, err
		}
	}
	return file, nil
}
