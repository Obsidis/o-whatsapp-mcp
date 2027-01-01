package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/obsidis/o-whatsapp-mcp/internal/mcpserver"
	"github.com/obsidis/o-whatsapp-mcp/internal/store"
)

// Cada cuánto una instancia sin la conexión vuelve a intentar tomarla.
const relayInterval = 3 * time.Second

const (
	reasonOther     = "another Claude Code session holds the WhatsApp connection. " + reasonOtherWhat
	reasonOtherWhat = "The account is linked; do not run `wa-mcp login`. " +
		"Reading still works here. To send from this session, tell the user which session holds it and ask whether to take it over; " +
		"only with their explicit yes call take_over. Or they can close that session: this one takes over by itself a few seconds later"
	reasonNotLinked = "no WhatsApp account is linked. The user has to run `wa-mcp login` in a terminal and scan the QR code, then restart this session"
)

// waSession es lo que el relevo necesita del cliente de WhatsApp.
type waSession interface {
	mcpserver.Sender
	mcpserver.ReadMarker
	mcpserver.ReceiptPrivacy
	Close()
}

// active es una conexión tomada: el lock, el cliente y, si hay comandos
// configurados, el conversor de adjuntos.
type active struct {
	lock     io.Closer
	client   waSession
	conv     mcpserver.MediaConverter
	notReady string // con el lock pero sin poder usar WhatsApp: por qué
	stop     func() // frena el trabajo en segundo plano de esta conexión
}

// acquireFunc intenta tomar la conexión. (nil, nil): la tiene otra
// instancia, hay que volver a intentar más tarde.
type acquireFunc func(ctx context.Context) (*active, error)

// relay es lo que ve el servidor MCP en lugar del cliente de WhatsApp.
// Solo una instancia de wa-mcp puede tener la conexión; las demás
// arrancan sin ella y la toman solas cuando la primera termina. No hay
// comunicación entre procesos: el único punto en común es el lock.
type relay struct {
	mu      sync.RWMutex
	cur     *active
	lostTo  string // quién nos sacó la conexión con take_over
	waiting bool   // hay un goroutine esperando el lock

	ctx     context.Context
	acquire acquireFunc
	every   time.Duration
	acqMu   sync.Mutex // un solo acquire a la vez dentro del proceso

	// askRelease le pide a quien tiene la conexión que la suelte y
	// devuelve cómo nombrarlo. holderName describe a quién la tiene.
	// Pueden ser nil (en tests): no hay relevo activo.
	askRelease func() (string, error)
	holderName func() string
}

// Cuánto espera take_over a que la otra instancia suelte el lock.
var takeOverWait = 15 * time.Second

func (r *relay) get() *active {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cur
}

func (r *relay) set(a *active) {
	r.mu.Lock()
	r.cur = a
	r.mu.Unlock()
}

// start hace un primer intento y, si la conexión la tiene otro, sigue
// intentando en segundo plano hasta que ctx termine. Un error del primer
// intento es fatal, como cualquier otro error de arranque.
func (r *relay) start(ctx context.Context, acquire acquireFunc, every time.Duration) error {
	r.ctx, r.acquire, r.every = ctx, acquire, every
	a, err := acquire(ctx)
	if err != nil {
		return err
	}
	if a != nil {
		r.set(a)
		return nil
	}
	fmt.Fprintln(os.Stderr, "wa-mcp: another instance holds the WhatsApp connection; this one will take over when it exits")
	r.wait()
	return nil
}

// tryTake intenta tomar el lock una vez. true si ahora la conexión es
// de esta instancia.
func (r *relay) tryTake() (bool, error) {
	r.acqMu.Lock()
	defer r.acqMu.Unlock()
	if r.get() != nil {
		return true, nil
	}
	a, err := r.acquire(r.ctx)
	if err != nil || a == nil {
		return false, err
	}
	// Si justo se está cerrando, no dejar la conexión abierta.
	if r.ctx.Err() != nil {
		a.close()
		return false, r.ctx.Err()
	}
	r.mu.Lock()
	r.cur, r.lostTo = a, ""
	r.mu.Unlock()
	return true, nil
}

// wait reintenta en segundo plano hasta tener la conexión.
func (r *relay) wait() {
	r.mu.Lock()
	if r.waiting {
		r.mu.Unlock()
		return
	}
	r.waiting = true
	r.mu.Unlock()
	go func() {
		defer func() {
			r.mu.Lock()
			r.waiting = false
			lost := r.cur == nil
			r.mu.Unlock()
			// Si la conexión se soltó justo después de tomarla, el pedido
			// de volver a esperar encontró esta espera todavía marcada.
			if lost && r.ctx.Err() == nil {
				r.wait()
			}
		}()
		t := time.NewTicker(r.every)
		defer t.Stop()
		for {
			select {
			case <-r.ctx.Done():
				return
			case <-t.C:
			}
			ok, err := r.tryTake()
			if err != nil {
				if r.ctx.Err() != nil {
					return
				}
				fmt.Fprintln(os.Stderr, "wa-mcp: could not take over the WhatsApp connection:", err)
				continue
			}
			if ok {
				fmt.Fprintln(os.Stderr, "wa-mcp: took over the WhatsApp connection")
				return
			}
		}
	}()
}

// release suelta la conexión porque otra sesión la pidió con take_over, y
// vuelve a esperar como cualquier instancia sin ella.
func (r *relay) release(by string) {
	r.mu.Lock()
	a := r.cur
	if a == nil {
		r.mu.Unlock()
		return
	}
	r.cur, r.lostTo = nil, by
	r.mu.Unlock()
	a.close()
	fmt.Fprintf(os.Stderr, "wa-mcp: handed the WhatsApp connection over to %s\n", by)
	r.wait()
}

// TakeOver le pide a la instancia que tiene la conexión que la suelte y
// la toma. Solo se llama con el sí explícito del usuario.
func (r *relay) TakeOver(ctx context.Context) (string, error) {
	if a := r.get(); a != nil {
		if a.notReady != "" {
			return "", fmt.Errorf("this session already holds the connection, but: %s", a.notReady)
		}
		return "This session already holds the WhatsApp connection; nothing to do.", nil
	}
	if r.askRelease == nil {
		return "", errors.New("take over is not available in this process")
	}
	from, err := r.askRelease()
	if err != nil {
		return "", err
	}
	deadline := time.Now().Add(takeOverWait)
	for {
		ok, err := r.tryTake()
		if ok {
			return fmt.Sprintf("Took over the WhatsApp connection from %s. That session can still read, "+
				"and it gets the connection back by itself when this one closes.", from), nil
		}
		if err != nil && ctx.Err() == nil && r.ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "wa-mcp: take over:", err)
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("%s did not release the connection within %s; ask the user to close that session", from, takeOverWait)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (a *active) close() {
	if a.stop != nil {
		a.stop()
	}
	if a.client != nil {
		a.client.Close()
	}
	if a.lock != nil {
		a.lock.Close()
	}
}

// Close suelta la conexión y el lock, si los tiene.
func (r *relay) Close() {
	r.mu.Lock()
	a := r.cur
	r.cur = nil
	r.mu.Unlock()
	if a != nil {
		a.close()
	}
}

// ready devuelve la conexión si se puede usar, o el motivo por el que no.
func (r *relay) ready() (*active, error) {
	a := r.get()
	switch {
	case a == nil:
		return nil, fmt.Errorf("%w: %s", mcpserver.ErrNoSender, r.reasonNone())
	case a.notReady != "":
		return nil, fmt.Errorf("%w: %s", mcpserver.ErrNoSender, a.notReady)
	}
	return a, nil
}

// reasonNone explica por qué no hay conexión, nombrando a quien la tiene.
func (r *relay) reasonNone() string {
	r.mu.RLock()
	lost := r.lostTo
	r.mu.RUnlock()
	who := ""
	if r.holderName != nil {
		who = r.holderName()
	}
	if lost != "" {
		return fmt.Sprintf("the session %q took over the WhatsApp connection at the user's request. ", lost) + reasonOtherWhat
	}
	if who != "" {
		return "another Claude Code session holds the WhatsApp connection: " + who + ". " + reasonOtherWhat
	}
	return reasonOther
}

// Ready lo consulta el servidor antes de gastar un token de confirmación
// o un lugar en el límite de envíos.
func (r *relay) Ready() error {
	_, err := r.ready()
	return err
}

func (r *relay) SendText(ctx context.Context, jid, text string) (string, error) {
	a, err := r.ready()
	if err != nil {
		return "", err
	}
	return a.client.SendText(ctx, jid, text)
}

func (r *relay) MarkRead(ctx context.Context, chatJID string, msgs []store.UnansweredRef) error {
	a, err := r.ready()
	if err != nil {
		return err
	}
	return a.client.MarkRead(ctx, chatJID, msgs)
}

func (r *relay) ReadReceiptsHidden(ctx context.Context) bool {
	a, err := r.ready()
	if err != nil {
		return false
	}
	return a.client.ReadReceiptsHidden(ctx)
}

func (r *relay) ConvertChat(ctx context.Context, chatJID, messageID string, notBefore time.Time, limit int) ([]store.MediaResult, error) {
	a, err := r.ready()
	if err != nil {
		return nil, err
	}
	if a.conv == nil {
		return nil, fmt.Errorf("attachment conversion is not configured")
	}
	return a.conv.ConvertChat(ctx, chatJID, messageID, notBefore, limit)
}
