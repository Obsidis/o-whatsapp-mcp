package main

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// processName returns the name of the program running with that pid.
// macOS has no /proc: the kernel is asked, and it gives the name of the
// executable (up to 16 characters).
func processName(pid int) (string, error) {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return "", err
	}
	if int(k.Proc.P_pid) != pid {
		return "", fmt.Errorf("no process with pid %d", pid)
	}
	return unix.ByteSliceToString(k.Proc.P_comm[:]), nil
}
