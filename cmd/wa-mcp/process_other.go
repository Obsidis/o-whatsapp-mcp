//go:build !darwin

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// processName devuelve el nombre del programa que corre con ese pid.
func processName(pid int) (string, error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return "", err
	}
	argv0, _, _ := strings.Cut(string(b), "\x00")
	return filepath.Base(argv0), nil
}
