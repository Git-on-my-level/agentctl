//go:build darwin

package adapter

import (
	"bytes"
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// openPTYMaster allocates a pseudo-terminal pair on macOS: open /dev/ptmx,
// grant and unlock the slave, and read its name with TIOCPTYGNAME.
func openPTYMaster() (int, string, error) {
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, "", fmt.Errorf("open /dev/ptmx: %w", err)
	}
	if err := unix.IoctlSetInt(fd, unix.TIOCPTYGRANT, 0); err != nil {
		unix.Close(fd)
		return -1, "", fmt.Errorf("grant pty: %w", err)
	}
	if err := unix.IoctlSetInt(fd, unix.TIOCPTYUNLK, 0); err != nil {
		unix.Close(fd)
		return -1, "", fmt.Errorf("unlock pty: %w", err)
	}
	// TIOCPTYGNAME writes the NUL-terminated slave path into a 128-byte buffer.
	name := make([]byte, 128)
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), uintptr(unix.TIOCPTYGNAME), uintptr(unsafe.Pointer(&name[0]))); errno != 0 {
		unix.Close(fd)
		return -1, "", fmt.Errorf("read pty name: %w", errno)
	}
	if end := bytes.IndexByte(name, 0); end >= 0 {
		name = name[:end]
	}
	if len(name) == 0 {
		unix.Close(fd)
		return -1, "", fmt.Errorf("read pty name: empty")
	}
	return fd, string(name), nil
}
