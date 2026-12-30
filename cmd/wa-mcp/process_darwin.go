package main

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// processName devuelve el nombre del programa que corre con ese pid.
// macOS no tiene /proc: se le pregunta al kernel, que da el nombre del
// ejecutable (hasta 16 caracteres).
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
