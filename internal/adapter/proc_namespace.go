package adapter

import (
	"errors"
	"strconv"
	"strings"
)

// ProcPIDNamespace verifies that numeric /proc paths use the caller's PID
// namespace. An inherited procfs mount can expose an ancestor's PIDs even
// though /proc/self/ns/pid describes the caller's own namespace.
func ProcPIDNamespace(inode func(string) (uint64, error)) (uint64, error) {
	self, err := inode("/proc/self/ns/pid")
	if err != nil {
		return 0, err
	}
	view, err := inode("/proc/1/ns/pid")
	if err != nil {
		return 0, err
	}
	if self == 0 || view != self {
		return 0, errors.New("procfs PID namespace is unproven")
	}
	return self, nil
}

// ProcOwnPIDNamespace validates that numeric /proc paths belong to the caller's
// own PID namespace without reading /proc/1/ns/pid, which ordinary non-root
// users on Linux often lack permission to stat. It checks NSpid in
// /proc/self/status (an inherited ancestor procfs exposes multiple NSpid fields
// or a different PID) and then stats /proc/self/ns/pid.
func ProcOwnPIDNamespace(pid int, read func(string) ([]byte, error), inode func(string) (uint64, error)) (uint64, error) {
	if pid <= 0 || read == nil || inode == nil {
		return 0, errors.New("procfs PID namespace is unproven")
	}
	status, err := read("/proc/self/status")
	if err != nil {
		return 0, err
	}
	matched := false
	target := strconv.Itoa(pid)
	for line := range strings.SplitSeq(string(status), "\n") {
		if value, found := strings.CutPrefix(line, "NSpid:"); found {
			ids := strings.Fields(value)
			if len(ids) == 1 && ids[0] == target {
				matched = true
			}
			break
		}
	}
	if !matched {
		return 0, errors.New("procfs PID namespace does not match the launcher")
	}
	self, err := inode("/proc/self/ns/pid")
	if err != nil {
		return 0, err
	}
	if self == 0 {
		return 0, errors.New("procfs PID namespace is unproven")
	}
	return self, nil
}
