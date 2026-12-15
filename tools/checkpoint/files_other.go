//go:build !darwin && !linux && !freebsd && !openbsd && !netbsd && !dragonfly

package main

import "os"

// Fail closed where this tool cannot enforce owner-only files and locking.
func privateDir(string, bool) (*os.File, error)    { return nil, unsafeFile }
func readFile(string, int64, bool) ([]byte, error) { return nil, unsafeFile }
func replace(*os.File, string, []byte) error       { return unsafeFile }
