package main

import (
	"context"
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
	reasonOther = "another Claude Code session holds the WhatsApp connection. The account is linked; do not run `wa-mcp login`. " +
		"Send from that session, or close it: this one takes over by itself a few seconds later. Reading still works here"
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
}

// acquireFunc intenta tomar la conexión. (nil, nil): la tiene otra
// instancia, hay que volver a intentar más tarde.
type acquireFunc func(ctx context.Context) (*active, error)

// relay es lo que ve el servidor MCP en lugar del cliente de WhatsApp.
// Solo una instancia de wa-mcp puede tener la conexión; las demás
// arrancan sin ella y la toman solas cuando la primera termina. No hay
// comunicación entre procesos: el único punto en común es el lock.
type relay struct {
	mu  sync.RWMutex
	cur *active
}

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
	a, err := acquire(ctx)
	if err != nil {
		return err
	}
	if a != nil {
		r.set(a)
		return nil
	}
	fmt.Fprintln(os.Stderr, "wa-mcp: another instance holds the WhatsApp connection; this one will take over when it exits")
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			a, err := acquire(ctx)
			if err != nil {
				fmt.Fprintln(os.Stderr, "wa-mcp: could not take over the WhatsApp connection:", err)
				continue
			}
			if a == nil {
				continue
			}
			// Si justo se está cerrando, no dejar la conexión abierta.
			if ctx.Err() != nil {
				a.close()
				return
			}
			r.set(a)
			fmt.Fprintln(os.Stderr, "wa-mcp: took over the WhatsApp connection")
			return
		}
	}()
	return nil
}

func (a *active) close() {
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
		return nil, fmt.Errorf("%w: %s", mcpserver.ErrNoSender, reasonOther)
	case a.notReady != "":
		return nil, fmt.Errorf("%w: %s", mcpserver.ErrNoSender, a.notReady)
	}
	return a, nil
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
