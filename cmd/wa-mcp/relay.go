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

// How often an instance without the connection tries to take it again.
const relayInterval = 3 * time.Second

const (
	reasonOther     = "another Claude Code session holds the WhatsApp connection. " + reasonOtherWhat
	reasonOtherWhat = "The account is linked; do not run `wa-mcp login`. " +
		"Reading still works here. To send from this session, tell the user which session holds it and ask whether to take it over; " +
		"only with their explicit yes call take_over. Or they can close that session: this one takes over by itself a few seconds later"
	reasonNotLinked = "no WhatsApp account is linked. The user has to run `wa-mcp login` in a terminal and scan the QR code, then restart this session"
)

// waSession is what the relay needs from the WhatsApp client.
type waSession interface {
	mcpserver.Sender
	mcpserver.ReadMarker
	mcpserver.ReceiptPrivacy
	Close()
}

// active is a connection that has been taken: the lock, the client and,
// if commands are configured, the attachment converter.
type active struct {
	lock     io.Closer
	client   waSession
	conv     mcpserver.MediaConverter
	notReady string // holds the lock but cannot use WhatsApp: why
	stop     func() // stops this connection's background work
}

// acquireFunc tries to take the connection. (nil, nil): another
// instance holds it, try again later.
type acquireFunc func(ctx context.Context) (*active, error)

// relay is what the MCP server sees in place of the WhatsApp client.
// Only one wa-mcp instance can hold the connection; the others start
// without it and take it by themselves when the first one exits. There is
// no communication between processes: the only shared point is the lock.
type relay struct {
	mu      sync.RWMutex
	cur     *active
	lostTo  string // who took the connection from us with take_over
	waiting bool   // a goroutine is waiting for the lock

	ctx     context.Context
	acquire acquireFunc
	every   time.Duration
	acqMu   sync.Mutex // one acquire at a time within the process

	// askRelease asks whoever holds the connection to release it and
	// returns how to name them. holderName describes who holds it.
	// They can be nil (in tests): there is no active handover.
	askRelease func() (string, error)
	holderName func() string
}

// How long take_over waits for the other instance to release the lock.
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

// start makes a first attempt and, if someone else holds the connection,
// keeps trying in the background until ctx ends. An error on the first
// attempt is fatal, like any other startup error.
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

// tryTake tries to take the lock once. true if the connection now
// belongs to this instance.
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
	// If it is shutting down right now, do not leave the connection open.
	if r.ctx.Err() != nil {
		a.close()
		return false, r.ctx.Err()
	}
	r.mu.Lock()
	r.cur, r.lostTo = a, ""
	r.mu.Unlock()
	return true, nil
}

// wait retries in the background until it has the connection.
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
			// If the connection was released right after taking it, the request
			// to wait again found this wait still marked.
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

// release lets go of the connection because another session asked for it
// with take_over, and waits again like any instance without it.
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

// TakeOver asks the instance that holds the connection to release it and
// takes it. It is only called with the user's explicit yes.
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

// Close releases the connection and the lock, if it holds them.
func (r *relay) Close() {
	r.mu.Lock()
	a := r.cur
	r.cur = nil
	r.mu.Unlock()
	if a != nil {
		a.close()
	}
}

// ready returns the connection if it can be used, or the reason why not.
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

// reasonNone explains why there is no connection, naming whoever holds it.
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

// Ready is checked by the server before it spends a confirmation token
// or a slot in the send rate limit.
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
