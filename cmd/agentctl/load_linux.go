//go:build !agentctl_test_idle

package main

import (
	"os"
	"strconv"
	"strings"
)

func localLoad5() float64 {
	data, err := os.ReadFile("/proc/loadavg")
	fields := strings.Fields(string(data))
	if err != nil || len(fields) < 2 {
		return 0
	}
	value, _ := strconv.ParseFloat(fields[1], 64)
	return value
}
