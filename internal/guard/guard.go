// Package guard concentra los controles de envío: allowlist local,
// confirmación en dos pasos, límite por minuto y log de envíos.
package guard

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// DefaultMaxPerMinute es el límite de envíos por minuto por defecto.
	DefaultMaxPerMinute = 5
	// TokenTTL es la vida de un token de confirmación.
	TokenTTL = 5 * time.Minute
	// MaxTextLen es el largo máximo de un mensaje saliente, en bytes.
	MaxTextLen = 4096

	maxPendingTokens = 64
	userServer       = "@s.whatsapp.net"
)

var (
	ErrRateLimited  = errors.New("per-minute send limit reached; wait before retrying")
	ErrBadToken     = errors.New("confirm_token is invalid, expired, or was issued for a different recipient or text; request a new preview")
	ErrMissingToken = errors.New("confirm=true requires the confirm_token returned by the preview")
)

// NormalizeRecipient convierte un teléfono o JID en un JID canónico.
// Acepta "+54 9 11 2233-4455", "5491122334455", "x@s.whatsapp.net",
// "x@g.us" o "x@lid" (identificador que usa WhatsApp cuando no expone el
// teléfono). No resuelve nombres.
func NormalizeRecipient(s string) (string, bool) {
	s = strings.TrimSpace(strings.TrimPrefix(s, "\ufeff"))
	if s == "" {
		return "", false
	}
	if user, server, ok := strings.Cut(s, "@"); ok {
		if user == "" || strings.ContainsAny(s, " \t\r\n") {
			return "", false
		}
		server = strings.ToLower(server)
		switch server {
		case "s.whatsapp.net", "lid":
			if !allDigits(user) {
				return "", false
			}
		case "g.us":
			if !groupUser(user) {
				return "", false
			}
		default:
			return "", false
		}
		return user + "@" + server, true
	}
	digits := strings.NewReplacer(" ", "", "-", "", "(", "", ")", "", ".", "").Replace(strings.TrimPrefix(s, "+"))
	if len(digits) < 7 || len(digits) > 15 || !allDigits(digits) {
		return "", false
	}
	return digits + userServer, true
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func groupUser(s string) bool {
	for _, r := range s {
		if (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return s != ""
}

// HashText devuelve el SHA-256 en hex del texto.
func HashText(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func bindingHash(jid, text string) string {
	sum := sha256.Sum256([]byte(jid + "\x00" + text))
	return hex.EncodeToString(sum[:])
}

type pending struct {
	binding string
	expires time.Time
}

// Decision es el resultado de Authorize.
type Decision struct {
	// Send indica que el envío está autorizado y ya consumió cupo.
	Send bool
	// Token viene cargado cuando Send es false: hace falta mostrar el
	// texto al usuario y repetir la llamada con confirm=true y este token.
	Token string
	// Allowlisted indica que la autorización vino de la allowlist.
	Allowlisted bool
}

// Guard es seguro para uso concurrente.
type Guard struct {
	allowlistPath string
	logPath       string
	maxPerMinute  int
	now           func() time.Time

	logMu  sync.Mutex
	mu     sync.Mutex
	sent   []time.Time
	tokens map[string]pending
}

// New crea un Guard. maxPerMinute <= 0 usa el default.
func New(allowlistPath, logPath string, maxPerMinute int) *Guard {
	if maxPerMinute <= 0 {
		maxPerMinute = DefaultMaxPerMinute
	}
	return &Guard{
		allowlistPath: allowlistPath,
		logPath:       logPath,
		maxPerMinute:  maxPerMinute,
		now:           time.Now,
		tokens:        map[string]pending{},
	}
}

// SetClock reemplaza el reloj (para tests).
func (g *Guard) SetClock(now func() time.Time) { g.now = now }

// ReadList lee un archivo de destinatarios editado a mano: un teléfono o
// JID por línea, con comentarios después de #. Devuelve los JID válidos
// y los números de línea que no pudo interpretar. Si el archivo no existe
// devuelve listas vacías.
func ReadList(path string) (jids []string, badLines []int, err error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "\ufeff"))
		if line == "" {
			continue
		}
		if j, ok := NormalizeRecipient(line); ok {
			jids = append(jids, j)
		} else {
			badLines = append(badLines, n)
		}
	}
	return jids, badLines, sc.Err()
}

// Allowed informa si el JID está en la allowlist. El archivo se relee en
// cada consulta porque se edita a mano. Una línea inválida no habilita a
// nadie; si el archivo no se puede leer, nadie está permitido.
func (g *Guard) Allowed(jid string) (bool, error) {
	list, _, err := ReadList(g.allowlistPath)
	if err != nil {
		return false, fmt.Errorf("cannot read the allowlist: %w", err)
	}
	for _, n := range list {
		if n == jid {
			return true, nil
		}
	}
	return false, nil
}

// ValidateText rechaza textos vacíos, demasiado largos o que no son UTF-8.
func ValidateText(text string) error {
	if strings.TrimSpace(text) == "" {
		return errors.New("the text is empty")
	}
	if !utf8.ValidString(text) {
		return errors.New("the text is not valid UTF-8")
	}
	if len(text) > MaxTextLen {
		return fmt.Errorf("the text is longer than %d bytes", MaxTextLen)
	}
	return nil
}

// Authorize decide si se puede enviar text a jid (ya normalizado).
//
//   - Destinatario en la allowlist: autoriza.
//   - confirm=true con un token emitido para ese mismo destinatario y texto:
//     autoriza y quema el token.
//   - Si no: no autoriza y devuelve un token nuevo para la vista previa.
//
// Cuando autoriza, consume un lugar del límite por minuto; si no hay
// lugar devuelve ErrRateLimited (y el token no se quema).
func (g *Guard) Authorize(jid, text string, confirm bool, token string) (Decision, error) {
	if err := ValidateText(text); err != nil {
		return Decision{}, err
	}
	allowed, err := g.Allowed(jid)
	if err != nil {
		return Decision{}, err
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	g.pruneLocked(now)

	if allowed {
		if err := g.takeSlotLocked(now); err != nil {
			return Decision{}, err
		}
		return Decision{Send: true, Allowlisted: true}, nil
	}

	if confirm {
		if token == "" {
			return Decision{}, ErrMissingToken
		}
		p, ok := g.tokens[token]
		want := bindingHash(jid, text)
		if !ok || subtle.ConstantTimeCompare([]byte(p.binding), []byte(want)) != 1 {
			return Decision{}, ErrBadToken
		}
		if err := g.takeSlotLocked(now); err != nil {
			return Decision{}, err
		}
		delete(g.tokens, token)
		return Decision{Send: true}, nil
	}

	tok, err := newToken()
	if err != nil {
		return Decision{}, err
	}
	if len(g.tokens) >= maxPendingTokens {
		g.dropOldestLocked()
	}
	g.tokens[tok] = pending{binding: bindingHash(jid, text), expires: now.Add(TokenTTL)}
	return Decision{Token: tok}, nil
}

// TakeSlot consume un lugar del límite por minuto para una acción que no
// pasa por Authorize (marcar como leído).
func (g *Guard) TakeSlot() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	g.pruneLocked(now)
	return g.takeSlotLocked(now)
}

func newToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func (g *Guard) pruneLocked(now time.Time) {
	for k, p := range g.tokens {
		if !now.Before(p.expires) {
			delete(g.tokens, k)
		}
	}
	cutoff := now.Add(-time.Minute)
	i := 0
	for i < len(g.sent) && !g.sent[i].After(cutoff) {
		i++
	}
	g.sent = g.sent[i:]
}

func (g *Guard) dropOldestLocked() {
	var oldest string
	var at time.Time
	for k, p := range g.tokens {
		if oldest == "" || p.expires.Before(at) {
			oldest, at = k, p.expires
		}
	}
	delete(g.tokens, oldest)
}

func (g *Guard) takeSlotLocked(now time.Time) error {
	if len(g.sent) >= g.maxPerMinute {
		return ErrRateLimited
	}
	g.sent = append(g.sent, now)
	return nil
}

// Resultados posibles de un intento de envío en sends.log.
const (
	OutcomeMarkedRead = "marked_read" // se avisó a WhatsApp que el chat fue leído
	OutcomeAuthorized = "authorized"  // autorizado: se anota antes de enviar
	OutcomeSent       = "sent"        // enviado
	OutcomeFailed     = "failed"      // autorizado, pero el envío falló
	OutcomePreview    = "preview"     // no enviado: se devolvió una vista previa
	OutcomeDenied     = "denied"      // rechazado: token, límite, chat excluido, sin conexión
)

type logEntry struct {
	TS      string `json:"ts"`
	To      string `json:"to"`
	SHA256  string `json:"text_sha256"`
	Outcome string `json:"outcome"`
	MsgID   string `json:"message_id,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// LogAttempt agrega una línea JSON a sends.log por cada intento de
// envío, incluidos los rechazados. Nunca guarda el texto, solo su hash.
func (g *Guard) LogAttempt(jid, text, outcome, msgID, reason string) error {
	line, err := json.Marshal(logEntry{
		TS:      g.now().UTC().Format(time.RFC3339),
		To:      jid,
		SHA256:  HashText(text),
		Outcome: outcome,
		MsgID:   msgID,
		Reason:  reason,
	})
	if err != nil {
		return err
	}
	g.logMu.Lock()
	defer g.logMu.Unlock()
	f, err := os.OpenFile(g.logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("cannot open the send log: %w", err)
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return err
	}
	return f.Sync()
}
