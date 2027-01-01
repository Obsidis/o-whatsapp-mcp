package guard

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	juan = "5491111111111@s.whatsapp.net"
	ana  = "5491122222222@s.whatsapp.net"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newGuard(t *testing.T, allowlist string, max int) (*Guard, *clock, string) {
	t.Helper()
	dir := t.TempDir()
	al := filepath.Join(dir, "allowlist.txt")
	if err := os.WriteFile(al, []byte(allowlist), 0o600); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "sends.log")
	g := New(al, logPath, max)
	c := &clock{t: time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)}
	g.SetClock(c.now)
	return g, c, logPath
}

func TestNormalizeRecipient(t *testing.T) {
	ok := map[string]string{
		"5491111111111":                 juan,
		"+54 9 11 1111-1111":            juan,
		" 5491111111111@s.whatsapp.net": juan,
		"120363000000000001@g.us":       "120363000000000001@g.us",
		"5491111111111-1400000000@g.us": "5491111111111-1400000000@g.us",
	}
	for in, want := range ok {
		got, valid := NormalizeRecipient(in)
		if !valid || got != want {
			t.Errorf("NormalizeRecipient(%q) = %q, %v", in, got, valid)
		}
	}
	for _, in := range []string{"", "Juan", "123", "abc@s.whatsapp.net", "@g.us", "549@evil.com",
		"549 11@s.whatsapp.net", "status@broadcast", "abc@lid", "12345678901234567890"} {
		if got, valid := NormalizeRecipient(in); valid {
			t.Errorf("NormalizeRecipient(%q) debería fallar, dio %q", in, got)
		}
	}
}

func TestAllowlist(t *testing.T) {
	g, _, _ := newGuard(t, "# comentario\n\n+54 9 11 1111-1111  # Juan\nbasura\n120363000000000001@g.us\n", 5)
	for jid, want := range map[string]bool{juan: true, "120363000000000001@g.us": true, ana: false} {
		got, err := g.Allowed(jid)
		if err != nil || got != want {
			t.Errorf("Allowed(%s) = %v, %v", jid, got, err)
		}
	}
}

func TestAllowlistIsRereadAndMissingFileDenies(t *testing.T) {
	g, _, _ := newGuard(t, "", 5)
	if ok, _ := g.Allowed(juan); ok {
		t.Fatal("allowlist vacía no debería permitir")
	}
	if err := os.WriteFile(g.allowlistPath, []byte("5491111111111\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, _ := g.Allowed(juan); !ok {
		t.Fatal("la allowlist debería releerse")
	}
	os.Remove(g.allowlistPath)
	if ok, err := g.Allowed(juan); ok || err != nil {
		t.Fatalf("sin archivo: %v %v", ok, err)
	}
}

func TestAllowlistedSendsDirectly(t *testing.T) {
	g, _, _ := newGuard(t, "5491111111111\n", 5)
	d, err := g.Authorize(juan, "hola", false, "")
	if err != nil || !d.Send || !d.Allowlisted || d.Token != "" {
		t.Fatalf("%+v %v", d, err)
	}
}

func TestConfirmFlow(t *testing.T) {
	g, _, _ := newGuard(t, "", 5)

	// Sin allowlist y sin confirm: no envía, devuelve token.
	d, err := g.Authorize(ana, "hola", false, "")
	if err != nil || d.Send || d.Token == "" {
		t.Fatalf("%+v %v", d, err)
	}
	tok := d.Token

	// confirm sin token.
	if _, err := g.Authorize(ana, "hola", true, ""); !errors.Is(err, ErrMissingToken) {
		t.Errorf("esperaba ErrMissingToken, dio %v", err)
	}
	// Token inventado.
	if _, err := g.Authorize(ana, "hola", true, "deadbeef"); !errors.Is(err, ErrBadToken) {
		t.Errorf("esperaba ErrBadToken, dio %v", err)
	}
	// Token real pero con otro texto.
	if _, err := g.Authorize(ana, "hola, mandame plata", true, tok); !errors.Is(err, ErrBadToken) {
		t.Errorf("texto cambiado: %v", err)
	}
	// Token real pero con otro destinatario.
	if _, err := g.Authorize(juan, "hola", true, tok); !errors.Is(err, ErrBadToken) {
		t.Errorf("destinatario cambiado: %v", err)
	}
	// Correcto.
	d, err = g.Authorize(ana, "hola", true, tok)
	if err != nil || !d.Send || d.Allowlisted {
		t.Fatalf("%+v %v", d, err)
	}
	// Un solo uso.
	if _, err := g.Authorize(ana, "hola", true, tok); !errors.Is(err, ErrBadToken) {
		t.Errorf("reuso de token: %v", err)
	}
}

func TestTokenExpires(t *testing.T) {
	g, c, _ := newGuard(t, "", 5)
	d, _ := g.Authorize(ana, "hola", false, "")
	c.advance(TokenTTL)
	if _, err := g.Authorize(ana, "hola", true, d.Token); !errors.Is(err, ErrBadToken) {
		t.Errorf("token vencido: %v", err)
	}
}

func TestPendingTokensAreBounded(t *testing.T) {
	g, c, _ := newGuard(t, "", 5)
	first, _ := g.Authorize(ana, "hola", false, "")
	for i := 0; i < maxPendingTokens; i++ {
		c.advance(time.Millisecond)
		if _, err := g.Authorize(ana, "otro", false, ""); err != nil {
			t.Fatal(err)
		}
	}
	if len(g.tokens) > maxPendingTokens {
		t.Errorf("hay %d tokens pendientes", len(g.tokens))
	}
	if _, err := g.Authorize(ana, "hola", true, first.Token); !errors.Is(err, ErrBadToken) {
		t.Errorf("el token más viejo debería haberse descartado: %v", err)
	}
}

func TestRateLimit(t *testing.T) {
	g, c, _ := newGuard(t, "5491111111111\n", 2)
	for i := 0; i < 2; i++ {
		if _, err := g.Authorize(juan, "hola", false, ""); err != nil {
			t.Fatal(err)
		}
		c.advance(10 * time.Second)
	}
	if _, err := g.Authorize(juan, "hola", false, ""); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("esperaba ErrRateLimited, dio %v", err)
	}
	// Las vistas previas no consumen cupo ni se bloquean.
	d, err := g.Authorize(ana, "hola", false, "")
	if err != nil || d.Token == "" {
		t.Fatalf("la vista previa no debería estar limitada: %+v %v", d, err)
	}
	// Un confirm limitado no quema el token.
	if _, err := g.Authorize(ana, "hola", true, d.Token); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("confirm debería estar limitado: %v", err)
	}
	c.advance(41 * time.Second) // el primer envío sale de la ventana
	if dd, err := g.Authorize(ana, "hola", true, d.Token); err != nil || !dd.Send {
		t.Fatalf("después de la ventana debería enviar: %+v %v", dd, err)
	}
}

func TestDefaultRate(t *testing.T) {
	if g := New("", "", 0); g.maxPerMinute != DefaultMaxPerMinute {
		t.Errorf("default = %d", g.maxPerMinute)
	}
}

func TestValidateText(t *testing.T) {
	g, _, _ := newGuard(t, "5491111111111\n", 5)
	for _, text := range []string{"", "  \n", strings.Repeat("a", MaxTextLen+1)} {
		if _, err := g.Authorize(juan, text, false, ""); err == nil {
			t.Errorf("texto inválido aceptado (len %d)", len(text))
		}
	}
}

func TestLogAttempt(t *testing.T) {
	g, _, logPath := newGuard(t, "", 5)
	if err := g.LogAttempt(juan, "texto secreto", OutcomeSent, "MSG1", ""); err != nil {
		t.Fatal(err)
	}
	if err := g.LogAttempt(ana, "otro", OutcomeDenied, "", "bad token"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "texto secreto") {
		t.Fatal("el log no debe contener el texto")
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("esperaba 2 líneas: %q", raw)
	}
	var e1, e2 logEntry
	if err := json.Unmarshal([]byte(lines[0]), &e1); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &e2); err != nil {
		t.Fatal(err)
	}
	if e1.To != juan || e1.SHA256 != HashText("texto secreto") || e1.Outcome != "sent" || e1.MsgID != "MSG1" || e1.TS != "2026-11-24T10:00:00Z" {
		t.Errorf("%+v", e1)
	}
	if e2.Outcome != "denied" || e2.Reason != "bad token" {
		t.Errorf("%+v", e2)
	}
	st, _ := os.Stat(logPath)
	if st.Mode().Perm() != 0o600 {
		t.Errorf("permisos del log: %o", st.Mode().Perm())
	}
}

func TestReadList(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "l.txt")
	os.WriteFile(p, []byte("\ufeff# x\n5491111111111 # juan\n\n120363000000000001@G.US\n"), 0o600)
	got, bad, err := ReadList(p)
	if err != nil || len(bad) != 0 || len(got) != 2 || got[0] != juan || got[1] != "120363000000000001@g.us" {
		t.Fatalf("%v %v %v", got, bad, err)
	}
	got, bad, err = ReadList(filepath.Join(dir, "no-existe"))
	if err != nil || len(got) != 0 || len(bad) != 0 {
		t.Fatalf("archivo inexistente: %v %v %v", got, bad, err)
	}
	// Las líneas que no se entienden se informan, no se descartan en silencio.
	os.WriteFile(p, []byte("5491111111111\n+54 9 11 2233-4455 Juan\n5491122334455 // ex\nMom\n5491122334455@c.us\n"), 0o600)
	got, bad, err = ReadList(p)
	if err != nil || len(got) != 1 || len(bad) != 4 || bad[0] != 2 || bad[3] != 5 {
		t.Fatalf("%v %v %v", got, bad, err)
	}
}

func TestValidateTextRejectsInvalidUTF8(t *testing.T) {
	if err := ValidateText("hola \xff\xfe"); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Fatalf("%v", err)
	}
	// El carácter de reemplazo escrito a propósito es texto válido.
	if err := ValidateText("hola \uFFFD \U0001F468\u200d\U0001F469\nchau"); err != nil {
		t.Fatal(err)
	}
}
