// Package guard holds the send controls: local allowlist, two-step
// confirmation, per-minute limit and send log.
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
	// DefaultMaxPerMinute is the default limit of sends per minute.
	DefaultMaxPerMinute = 5
	// TokenTTL is the lifetime of a confirmation token.
	TokenTTL = 5 * time.Minute
	// MaxTextLen is the maximum length of an outgoing message, in bytes.
	MaxTextLen = 4096

	maxPendingTokens = 64
	userServer       = "@s.whatsapp.net"
)

var (
	ErrRateLimited  = errors.New("per-minute send limit reached; wait before retrying")
	ErrBadToken     = errors.New("confirm_token is invalid, expired, or was issued for a different recipient or text; request a new preview")
	ErrMissingToken = errors.New("confirm=true requires the confirm_token returned by the preview")
)

// NormalizeRecipient turns a phone number or JID into a canonical JID.
// It accepts "+54 9 11 2233-4455", "5491122334455", "x@s.whatsapp.net",
// "x@g.us" or "x@lid" (the identifier WhatsApp uses when it does not
// expose the phone number). It does not resolve names.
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

// HashText returns the hex SHA-256 of the text.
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

// Decision is the result of Authorize.
type Decision struct {
	// Send means the send is authorized and has already used a slot.
	Send bool
	// Token is set when Send is false: the text has to be shown to the
	// user and the call repeated with confirm=true and this token.
	Token string
	// Allowlisted means the authorization came from the allowlist.
	Allowlisted bool
}

// Guard is safe for concurrent use.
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

// New creates a Guard. maxPerMinute <= 0 uses the default.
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

// SetClock replaces the clock (for tests).
func (g *Guard) SetClock(now func() time.Time) { g.now = now }

// ReadList reads a hand-edited recipients file: one phone number or JID
// per line, with comments after #. It returns the valid JIDs and the
// line numbers it could not parse. If the file does not exist it returns
// empty lists.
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

// Allowed reports whether the JID is in the allowlist. The file is read
// again on every check because it is edited by hand. An invalid line
// allows nobody; if the file cannot be read, nobody is allowed.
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

// ValidateText rejects texts that are empty, too long or not UTF-8.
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

// Authorize decides whether text can be sent to jid (already normalized).
//
//   - Recipient in the allowlist: it authorizes.
//   - confirm=true with a token issued for that same recipient and text:
//     it authorizes and burns the token.
//   - Otherwise: it does not authorize and returns a new token for the preview.
//
// When it authorizes, it uses one slot of the per-minute limit; if there
// is no slot it returns ErrRateLimited (and the token is not burned).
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

// TakeSlot uses one slot of the per-minute limit for an action that does
// not go through Authorize (marking as read).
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

// Possible outcomes of a send attempt in sends.log.
const (
	OutcomeMarkedRead = "marked_read" // WhatsApp was told the chat was read
	OutcomeAuthorized = "authorized"  // authorized: logged before sending
	OutcomeSent       = "sent"        // sent
	OutcomeFailed     = "failed"      // authorized, but the send failed
	OutcomePreview    = "preview"     // not sent: a preview was returned
	OutcomeDenied     = "denied"      // rejected: token, limit, excluded chat, no connection
)

type logEntry struct {
	TS      string `json:"ts"`
	To      string `json:"to"`
	SHA256  string `json:"text_sha256"`
	Outcome string `json:"outcome"`
	MsgID   string `json:"message_id,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// LogAttempt appends one JSON line to sends.log for each send attempt,
// including the rejected ones. It never stores the text, only its hash.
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
