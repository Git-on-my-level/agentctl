//go:build darwin || linux

package adapter

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

// ptyColumns and ptyRows size the terminal wide enough that an interactive
// CLI prints a session URL on one line.
const (
	ptyColumns = 240
	ptyRows    = 60
)

// startTerminal allocates a PTY and wires cmd to its slave as stdin, stdout,
// stderr and controlling terminal, in a new session whose process group the
// adapter signals as usual. The caller closes the returned slave after
// cmd.Start, and owns master. Stdlib and golang.org/x/sys/unix only.
func startTerminal(cmd *exec.Cmd, rows, columns uint16) (master *os.File, slave *os.File, err error) {
	fd, name, err := openPTYMaster()
	if err != nil {
		return nil, nil, err
	}
	if rows == 0 || columns == 0 {
		rows, columns = ptyRows, ptyColumns
	}
	// A non-blocking master joins Go's poller, so Close interrupts a
	// pending Read and the handshake never strands its reader.
	if err := unix.SetNonblock(fd, true); err != nil {
		unix.Close(fd)
		return nil, nil, fmt.Errorf("set pty non-blocking: %w", err)
	}
	master = os.NewFile(uintptr(fd), "/dev/ptmx")
	slave, err = os.OpenFile(name, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		master.Close()
		return nil, nil, fmt.Errorf("open pty slave: %w", err)
	}
	// Set window size after opening the slave: Darwin resets t_winsize to 0x0 on first slave open.
	_ = unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: rows, Col: columns})
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	// Setsid makes the child a session and process-group leader, so group
	// signals reach it exactly as Setpgid would; Setctty gives it the slave
	// (child fd 0) as its controlling terminal.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	return master, slave, nil
}

// terminalSupported reports whether this platform can run a PTY launch.
func terminalSupported() bool { return true }
