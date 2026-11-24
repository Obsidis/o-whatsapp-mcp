package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPrepareCreatesPrivateTree(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "wa-mcp")
	p, err := Prepare(dir)
	if err != nil {
		t.Fatal(err)
	}
	assertPerm(t, p.Dir, 0o700)
	for _, f := range []string{p.SessionDB, p.MessagesDB, p.Allowlist, p.Blocklist, p.SendLog, p.Lock} {
		assertPerm(t, f, 0o600)
	}
}

func TestPrepareTightensExistingPermsAndKeepsContent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "wa-mcp")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	allow := filepath.Join(dir, "allowlist.txt")
	if err := os.WriteFile(allow, []byte("5491100000000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(allow, 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := Prepare(dir)
	if err != nil {
		t.Fatal(err)
	}
	assertPerm(t, p.Dir, 0o700)
	assertPerm(t, p.Allowlist, 0o600)
	got, _ := os.ReadFile(p.Allowlist)
	if string(got) != "5491100000000\n" {
		t.Fatalf("el contenido de la allowlist cambió: %q", got)
	}
}

func assertPerm(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := st.Mode().Perm(); got != want {
		t.Errorf("%s: permisos %o, esperaba %o", path, got, want)
	}
}

func TestSymlinksAreRefused(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "wa-mcp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(outside, 0o644); err != nil { // el umask del proceso puede haberlo cerrado
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "sends.log")); err != nil {
		t.Fatal(err)
	}
	if _, err := Prepare(dir); err == nil {
		t.Fatal("un enlace simbólico dentro de la carpeta de datos debería rechazarse")
	}
	st, _ := os.Stat(outside)
	if st.Mode().Perm() != 0o644 {
		t.Errorf("se tocaron los permisos de un archivo externo: %o", st.Mode().Perm())
	}
}

func TestOddPathsAreRefused(t *testing.T) {
	for _, name := range []string{"a?b", "a#b", "a%b"} {
		if _, err := Prepare(filepath.Join(t.TempDir(), name)); err == nil {
			t.Errorf("%q debería rechazarse", name)
		}
	}
}
