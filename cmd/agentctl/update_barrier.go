package main

import (
	"context"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/updatecheck"
)

const (
	defaultOwnerBarrierWait = 30 * time.Second
	// reexecEnv holds the pid that already restarted once, which bounds the
	// restart to one. A pid keeps an inherited copy from affecting children.
	reexecEnv = "AGENTCTL_UPDATE_REEXEC_PID"
)

// startsOwner reports whether args will own an execution. Plans and help are
// read-only, so they neither wait nor restart.
func startsOwner(args []string) bool {
	if len(args) == 0 || !ownerSubcommands[args[0]] {
		return false
	}
	for i := 1; i < len(args) && args[i] != "--"; i++ {
		switch {
		case commandFlagTakesValue(args[0], args[i]):
			i++
		case args[i] == "--plan" || args[i] == "--help" || args[i] == "-h":
			return false
		}
	}
	return true
}

// ownerBarrier orders owner startup against an update that counts live owners.
// An owner that started on the replaced executable restarts on the installed
// one, so it never writes the journal from the earlier release. If the update
// outlasts the wait, the owner proceeds and reports it.
func (a *app) ownerBarrier(ctx context.Context, args []string) *output.Warning {
	if !startsOwner(args) {
		return nil
	}
	statePath, _, err := updatecheck.DefaultPaths(a.getenv)
	if err != nil {
		return nil
	}
	wait := a.ownerBarrierWait
	if wait == 0 {
		wait = defaultOwnerBarrierWait
	}
	replaced := false
	updating := updatecheck.OwnerBarrier(ctx, statePath, wait, func() {
		replaced = a.executableReplaced != nil && a.executableReplaced()
	})
	if replaced && a.reexec != nil {
		_ = a.reexec() // returns only on failure
	}
	if !updating && !replaced {
		return nil
	}
	return &output.Warning{Code: "started_during_update",
		Message: "this execution started while an agentctl update was replacing the executable; a later journal write can fail if the releases cannot share a journal",
		Details: map[string]any{"update_in_progress": updating, "executable_replaced": replaced}}
}

// enableReexec records which file this process is running. Linux reads it from
// the kernel. Elsewhere it is the file at the executable path as main starts.
func (a *app) enableReexec() {
	restarted := os.Getenv(reexecEnv) == strconv.Itoa(os.Getpid())
	_ = os.Unsetenv(reexecEnv)
	executable, err := os.Executable()
	if err != nil {
		return
	}
	running, err := os.Stat("/proc/self/exe")
	if err != nil {
		if running, err = os.Stat(executable); err != nil {
			return
		}
	}
	a.executableReplaced = func() bool {
		installed, err := os.Stat(executable)
		return err == nil && !os.SameFile(running, installed)
	}
	if restarted {
		return
	}
	a.reexec = func() error {
		env := []string{reexecEnv + "=" + strconv.Itoa(os.Getpid())}
		for _, entry := range os.Environ() {
			if !strings.HasPrefix(entry, reexecEnv+"=") {
				env = append(env, entry)
			}
		}
		return syscall.Exec(executable, os.Args, env)
	}
}
