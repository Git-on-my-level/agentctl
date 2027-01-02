//go:build !agentctl_test_idle

package main

import (
	"encoding/binary"

	"golang.org/x/sys/unix"
)

func localLoad5() float64 {
	// Darwin's struct loadavg has three uint32 fixed-point samples followed
	// by an aligned long scale. Both supported Darwin architectures are 64-bit.
	data, err := unix.SysctlRaw("vm.loadavg")
	if err != nil || len(data) != 24 {
		return 0
	}
	scale := binary.NativeEndian.Uint64(data[16:])
	if scale == 0 {
		return 0
	}
	return float64(binary.NativeEndian.Uint32(data[4:])) / float64(scale)
}
