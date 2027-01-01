// Package config resolves the data paths and enforces their permissions.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	dirPerm  = 0o700
	filePerm = 0o600
)

// Paths groups all the paths inside the data directory.
type Paths struct {
	Dir        string
	SessionDB  string
	MessagesDB string
	Allowlist  string
	Blocklist  string
	SendLog    string
	Lock       string
}

// DefaultDir returns ~/.local/share/wa-mcp.
func DefaultDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot resolve the home directory: %w", err)
	}
	return filepath.Join(home, ".local", "share", "wa-mcp"), nil
}

// Prepare creates the data directory (0700) and the files (0600) if they
// do not exist, and fixes the permissions if they already existed with
// looser ones. It also sets umask 0077 so that SQLite's auxiliary files
// (-wal, -shm) are created private.
func Prepare(dir string) (Paths, error) {
	if dir == "" {
		return Paths{}, errors.New("the data directory is empty")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return Paths{}, err
	}
	// The path ends up inside a SQLite URI: these characters would break it.
	if strings.ContainsAny(abs, "?#%") {
		return Paths{}, fmt.Errorf("the data directory path cannot contain ?, # or %%: %s", abs)
	}
	syscall.Umask(0o077)

	if err := os.MkdirAll(abs, dirPerm); err != nil {
		return Paths{}, fmt.Errorf("cannot create %s: %w", abs, err)
	}
	if err := os.Chmod(abs, dirPerm); err != nil {
		return Paths{}, fmt.Errorf("cannot set permissions on %s: %w", abs, err)
	}

	p := Paths{
		Dir:        abs,
		SessionDB:  filepath.Join(abs, "session.db"),
		MessagesDB: filepath.Join(abs, "messages.db"),
		Allowlist:  filepath.Join(abs, "allowlist.txt"),
		Blocklist:  filepath.Join(abs, "blocklist.txt"),
		SendLog:    filepath.Join(abs, "sends.log"),
		Lock:       filepath.Join(abs, "wa-mcp.lock"),
	}
	for _, f := range []string{p.SessionDB, p.MessagesDB, p.SendLog, p.Lock} {
		if err := EnsurePrivateFile(f, nil); err != nil {
			return Paths{}, err
		}
	}
	if err := EnsurePrivateFile(p.Allowlist, []byte(allowlistHeader)); err != nil {
		return Paths{}, err
	}
	if err := EnsurePrivateFile(p.Blocklist, []byte(blocklistHeader)); err != nil {
		return Paths{}, err
	}
	// SQLite auxiliary files that may be left over from before.
	for _, db := range []string{p.SessionDB, p.MessagesDB} {
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if _, err := os.Stat(db + suffix); err == nil {
				_ = os.Chmod(db+suffix, filePerm)
			}
		}
	}
	return p, nil
}

// EnsurePrivateFile creates the file with 0600 (with optional initial
// content) or, if it already exists, fixes its permissions without
// touching the content.
func EnsurePrivateFile(path string, initial []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, filePerm)
	switch {
	case err == nil:
		_, werr := f.Write(initial)
		cerr := f.Close()
		if werr != nil {
			return werr
		}
		if cerr != nil {
			return cerr
		}
	case !errors.Is(err, os.ErrExist):
		return fmt.Errorf("cannot create %s: %w", path, err)
	}
	// Never follow a link: chmod and the later open would act on a file
	// outside the data directory.
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file (symlinks are not allowed in the data directory)", path)
	}
	if err := os.Chmod(path, filePerm); err != nil {
		return fmt.Errorf("cannot set permissions on %s: %w", path, err)
	}
	return nil
}

const allowlistHeader = `# Recipients that send_message may write to without the confirmation step.
# One per line: phone number with country code (5491122334455) or full
# JID (5491122334455@s.whatsapp.net, 1203630xxxx@g.us).
# Text after # is a comment. Edit this file by hand.
`

const blocklistHeader = `# Excluded chats: never stored, never returned, never sent to.
# One per line: phone number with country code (5491122334455) or full
# JID (5491122334455@s.whatsapp.net, 1203630xxxx@g.us).
# Text after # is a comment. A line that cannot be understood stops the
# server from starting, so a typo never leaves a chat exposed.
# Read at startup: restart every Claude Code session after editing.
# Adding a chat here DELETES its stored messages on the next start.
# It excludes the chat, not the person: their messages in group chats
# stay visible unless the group is listed too.
`
