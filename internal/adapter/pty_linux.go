//go:build linux

package adapter

import (
	"fmt"
	"strconv"

	"golang.org/x/sys/unix"
)

// openPTYMaster allocates a pseudo-terminal pair on Linux: open /dev/ptmx,
// unlock the slave with TIOCSPTLCK and read its number with TIOCGPTN.
func openPTYMaster() (int, string, error) {
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, "", fmt.Errorf("open /dev/ptmx: %w", err)
	}
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		unix.Close(fd)
		return -1, "", fmt.Errorf("unlock pty: %w", err)
	}
	number, err := unix.IoctlGetUint32(fd, unix.TIOCGPTN)
	if err != nil {
		unix.Close(fd)
		return -1, "", fmt.Errorf("read pty number: %w", err)
	}
	return fd, "/dev/pts/" + strconv.FormatUint(uint64(number), 10), nil
}
