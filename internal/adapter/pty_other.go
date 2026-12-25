//go:build !darwin && !linux

package adapter

import (
	"os"
	"os/exec"
)

// startTerminal is unavailable: claude-cloud's interactive launcher needs a
// Unix pseudo-terminal.
func startTerminal(*exec.Cmd, uint16, uint16) (*os.File, *os.File, error) {
	return nil, nil, capabilityError(CapabilityLaunch, "claude-cloud needs a Unix pseudo-terminal (macOS or Linux) to start a cloud session")
}

func terminalSupported() bool { return false }
