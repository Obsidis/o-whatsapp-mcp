// Package config resuelve las rutas de datos y garantiza sus permisos.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

const (
	dirPerm  = 0o700
	filePerm = 0o600
)

// Paths agrupa todas las rutas dentro de la carpeta de datos.
type Paths struct {
	Dir        string
	SessionDB  string
	MessagesDB string
	Allowlist  string
	Blocklist  string
	SendLog    string
	Lock       string
}

// DefaultDir devuelve ~/.local/share/wa-mcp.
func DefaultDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("no pude resolver el home: %w", err)
	}
	return filepath.Join(home, ".local", "share", "wa-mcp"), nil
}

// Prepare crea la carpeta de datos (0700) y los archivos (0600) si no
// existen, y corrige los permisos si ya existían con otros más abiertos.
// También fija umask 0077 para que los archivos auxiliares de SQLite
// (-wal, -shm) nazcan privados.
func Prepare(dir string) (Paths, error) {
	if dir == "" {
		return Paths{}, errors.New("carpeta de datos vacía")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return Paths{}, err
	}
	syscall.Umask(0o077)

	if err := os.MkdirAll(abs, dirPerm); err != nil {
		return Paths{}, fmt.Errorf("no pude crear %s: %w", abs, err)
	}
	if err := os.Chmod(abs, dirPerm); err != nil {
		return Paths{}, fmt.Errorf("no pude fijar permisos de %s: %w", abs, err)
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
	// Archivos auxiliares de SQLite que puedan haber quedado de antes.
	for _, db := range []string{p.SessionDB, p.MessagesDB} {
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if _, err := os.Stat(db + suffix); err == nil {
				_ = os.Chmod(db+suffix, filePerm)
			}
		}
	}
	return p, nil
}

// EnsurePrivateFile crea el archivo con 0600 (con contenido inicial
// opcional) o, si ya existe, le corrige los permisos sin tocar el contenido.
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
		return fmt.Errorf("no pude crear %s: %w", path, err)
	}
	if err := os.Chmod(path, filePerm); err != nil {
		return fmt.Errorf("no pude fijar permisos de %s: %w", path, err)
	}
	return nil
}

const allowlistHeader = `# Destinatarios a los que send_message puede enviar sin confirmación.
# Un destinatario por línea: teléfono con código de país (5491122334455)
# o JID completo (5491122334455@s.whatsapp.net, 1203630xxxx@g.us).
# Las líneas que empiezan con # se ignoran. Este archivo se edita a mano.
`

const blocklistHeader = `# Chats excluidos: nunca se guardan, nunca se devuelven y no se les envía.
# Un chat por línea: teléfono con código de país (5491122334455) o JID
# completo (5491122334455@s.whatsapp.net, 1203630xxxx@g.us).
# Se lee al arrancar. Al agregar un chat acá, sus mensajes ya guardados
# se BORRAN de la base local en el próximo arranque.
# Excluye el chat, no a la persona: sus mensajes en grupos siguen visibles.
`
