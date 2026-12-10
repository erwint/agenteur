//go:build !darwin

package main

import (
	"os"
	"strconv"
	"strings"
)

// processArgs returns a process's command line, or nil if it can't be read.
func processArgs(pid int) []string {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimRight(string(data), "\x00"), "\x00")
}
