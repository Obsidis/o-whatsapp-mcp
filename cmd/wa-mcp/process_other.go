//go:build !darwin

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// processName returns the name of the program running with that pid.
func processName(pid int) (string, error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return "", err
	}
	argv0, _, _ := strings.Cut(string(b), "\x00")
	return filepath.Base(argv0), nil
}
