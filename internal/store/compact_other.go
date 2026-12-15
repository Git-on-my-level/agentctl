//go:build !darwin && !linux

package store

var platformCompactLocker compactLocker
