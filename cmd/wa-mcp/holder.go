package main

import (
	"bufio"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// holder is who holds the connection: the instance that takes the lock
// writes it to the lock file, so that the others can name it and ask it
// to release the connection.
type holder struct {
	PID     int
	Session string // name of the directory it runs from (the task)
}

func (h holder) String() string {
	if h.Session == "" {
		return fmt.Sprintf("pid %d", h.PID)
	}
	return fmt.Sprintf("%q (pid %d)", h.Session, h.PID)
}

// sessionName names this instance after the directory Claude Code
// started it from.
func sessionName() string {
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return filepath.Base(wd)
}

// writeHolder writes this instance's details to the lock file, which
// it already holds.
func writeHolder(f *os.File, h holder) error {
	session := strings.ReplaceAll(h.Session, "\n", " ")
	b := []byte(fmt.Sprintf("pid=%d\nsession=%s\n", h.PID, session))
	// Write first and truncate afterwards: whoever reads in between
	// never finds the file empty.
	if _, err := f.WriteAt(b, 0); err != nil {
		return err
	}
	return f.Truncate(int64(len(b)))
}

// heldLock is the lock once taken. Releasing it clears the holder's details,
// so that nobody asks a process that no longer holds the connection for it.
type heldLock struct{ f *os.File }

func (l heldLock) Close() error { return releaseLock(l.f) }

func releaseLock(f *os.File) error {
	f.Truncate(0)
	return f.Close()
}

// readHolder reads who holds the connection. PID zero: the file is empty,
// for example because the holder is an old version that does not write it.
func readHolder(path string) (holder, error) {
	f, err := os.Open(path)
	if err != nil {
		return holder{}, err
	}
	defer f.Close()
	var h holder
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if !ok {
			continue
		}
		switch k {
		case "pid":
			h.PID, _ = strconv.Atoi(v)
		case "session":
			h.Session = v
		}
	}
	return h, sc.Err()
}

// isWaMCP confirms that pid is a live wa-mcp, so that no signal is sent
// to another process that reused the number.
func isWaMCP(pid int) bool {
	if pid <= 0 {
		return false
	}
	name, err := processName(pid)
	return err == nil && name == "wa-mcp"
}

var errOldHolder = errors.New("the session holding the WhatsApp connection runs an older wa-mcp that cannot hand it over; " +
	"ask the user to close that Claude Code session (or restart it) and this one takes over by itself a few seconds later")

// requestPath is where the instance asking for the handover leaves its name.
func requestPath(lockPath string) string {
	return filepath.Join(filepath.Dir(lockPath), "takeover.req")
}

// askRelease asks the instance that holds the connection to release it.
// It returns who was asked.
func askRelease(lockPath, me string) (holder, error) {
	h, err := readHolder(lockPath)
	if err != nil {
		return holder{}, err
	}
	if h.PID == 0 {
		return h, errOldHolder
	}
	if h.PID == os.Getpid() {
		return h, errors.New("this session already holds the lock")
	}
	if !isWaMCP(h.PID) {
		return h, fmt.Errorf("the lock names pid %d, which is not a running wa-mcp; try again in a few seconds", h.PID)
	}
	if err := os.WriteFile(requestPath(lockPath), []byte(me), 0o600); err != nil {
		return h, err
	}
	if err := syscall.Kill(h.PID, syscall.SIGUSR1); err != nil {
		return h, fmt.Errorf("could not ask %s to release the connection: %w", h, err)
	}
	return h, nil
}

// takeRequest reads and deletes the handover request: who asked for it.
func takeRequest(lockPath string) string {
	p := requestPath(lockPath)
	b, err := os.ReadFile(p)
	os.Remove(p)
	if err != nil {
		return "another session"
	}
	if s := strings.TrimSpace(string(b)); s != "" {
		return s
	}
	return "another session"
}

// sessionLinked checks, without opening the session, whether session.db
// has a linked device. A file with data is not enough: WhatsApp can
// unlink the device and the file stays.
func sessionLinked(path string) (bool, error) {
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return false, err
	}
	defer db.Close()
	var n int
	err = db.QueryRow("SELECT count(*) FROM whatsmeow_device").Scan(&n)
	if err != nil && strings.Contains(err.Error(), "no such table") {
		return false, nil
	}
	return n > 0, err
}
