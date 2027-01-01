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

// holder es quién tiene la conexión: lo escribe en el archivo del lock la
// instancia que lo toma, para que las demás puedan nombrarla y pedirle
// que la suelte.
type holder struct {
	PID     int
	Session string // nombre de la carpeta desde la que corre (la tarea)
}

func (h holder) String() string {
	if h.Session == "" {
		return fmt.Sprintf("pid %d", h.PID)
	}
	return fmt.Sprintf("%q (pid %d)", h.Session, h.PID)
}

// sessionName nombra a esta instancia por la carpeta desde la que la
// arrancó Claude Code.
func sessionName() string {
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return filepath.Base(wd)
}

// writeHolder deja los datos de esta instancia en el archivo del lock,
// que ya tiene tomado.
func writeHolder(f *os.File, h holder) error {
	session := strings.ReplaceAll(h.Session, "\n", " ")
	b := []byte(fmt.Sprintf("pid=%d\nsession=%s\n", h.PID, session))
	// Primero se escribe y después se recorta: quien lea en el medio
	// nunca encuentra el archivo vacío.
	if _, err := f.WriteAt(b, 0); err != nil {
		return err
	}
	return f.Truncate(int64(len(b)))
}

// heldLock es el lock tomado. Al soltarlo borra los datos de quien lo
// tenía, para que nadie le pida la conexión a un proceso que ya no la tiene.
type heldLock struct{ f *os.File }

func (l heldLock) Close() error { return releaseLock(l.f) }

func releaseLock(f *os.File) error {
	f.Truncate(0)
	return f.Close()
}

// readHolder lee quién tiene la conexión. PID cero: el archivo está vacío,
// por ejemplo porque la tiene una versión vieja que no lo escribe.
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

// isWaMCP confirma que pid es un wa-mcp vivo, para no mandarle una señal
// a otro proceso que reusó el número.
func isWaMCP(pid int) bool {
	if pid <= 0 {
		return false
	}
	name, err := processName(pid)
	return err == nil && name == "wa-mcp"
}

var errOldHolder = errors.New("the session holding the WhatsApp connection runs an older wa-mcp that cannot hand it over; " +
	"ask the user to close that Claude Code session (or restart it) and this one takes over by itself a few seconds later")

// requestPath es donde la instancia que pide el relevo deja su nombre.
func requestPath(lockPath string) string {
	return filepath.Join(filepath.Dir(lockPath), "takeover.req")
}

// askRelease le pide a la instancia que tiene la conexión que la suelte.
// Devuelve a quién se la pidió.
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

// takeRequest lee y borra el pedido de relevo: quién lo pidió.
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

// sessionLinked mira, sin abrir la sesión, si session.db tiene un
// dispositivo vinculado. Un archivo con datos no alcanza: WhatsApp puede
// desvincular el dispositivo y el archivo queda.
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
