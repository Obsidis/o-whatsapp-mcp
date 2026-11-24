// Package wa conecta con WhatsApp como dispositivo vinculado (whatsmeow),
// vuelca los eventos en la base de mensajes y envía textos.
// Es el único paquete que abre conexiones de red, y solo hacia WhatsApp.
package wa

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"

	"github.com/obsidis/whatsapp-mcp/internal/store"
)

var (
	ErrAlreadyLinked = errors.New("ya hay una sesión vinculada")
	ErrNotLinked     = errors.New("no hay sesión de WhatsApp vinculada: corré `wa-mcp login`")
	ErrNotConnected  = errors.New("sin conexión con WhatsApp en este momento")
)

const (
	dbTimeout   = 30 * time.Second
	sendTimeout = 30 * time.Second
)

type Client struct {
	cli       *whatsmeow.Client
	container *sqlstore.Container
	st        *store.Store
	log       waLog.Logger

	lastSync atomic.Int64 // unix nano del último evento de sincronización
	synced   atomic.Int64 // mensajes guardados en esta ejecución

	syncingContacts atomic.Bool
}

// Open abre la sesión de whatsmeow (sin conectar todavía).
func Open(ctx context.Context, sessionDSN string, st *store.Store, logOut io.Writer) (*Client, error) {
	logger := newLogger(logOut, "wa")
	wastore.SetOSInfo("wa-mcp", [3]uint32{0, 1, 0})
	container, err := sqlstore.New(ctx, "sqlite", sessionDSN, logger.Sub("db"))
	if err != nil {
		return nil, fmt.Errorf("no pude abrir la sesión: %w", err)
	}
	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		container.Close()
		return nil, fmt.Errorf("no pude leer el dispositivo: %w", err)
	}
	c := &Client{container: container, st: st, log: logger}
	c.cli = whatsmeow.NewClient(device, logger.Sub("client"))
	c.cli.AddEventHandler(c.handle)
	return c, nil
}

// Linked informa si ya se vinculó un dispositivo.
func (c *Client) Linked() bool { return c.cli.Store.ID != nil }

// Connect abre la conexión con WhatsApp. Requiere sesión vinculada, así
// nunca dispara un QR desde `serve`.
func (c *Client) Connect() error {
	if !c.Linked() {
		return ErrNotLinked
	}
	return c.cli.Connect()
}

func (c *Client) Close() {
	c.cli.Disconnect()
	c.container.Close()
}

// Login muestra el QR en out, espera la vinculación y deja correr la
// sincronización inicial del historial hasta que se calme.
func (c *Client) Login(ctx context.Context, out io.Writer) error {
	if c.Linked() {
		return ErrAlreadyLinked
	}
	qr, err := c.cli.GetQRChannel(ctx)
	if err != nil {
		return err
	}
	if err := c.cli.Connect(); err != nil {
		return err
	}
	paired := false
	for item := range qr {
		switch item.Event {
		case "code":
			fmt.Fprintln(out, "\nEscaneá este código desde WhatsApp > Dispositivos vinculados > Vincular un dispositivo:")
			qrterminal.GenerateHalfBlock(item.Code, qrterminal.L, out)
		case "success":
			paired = true
		default:
			if item.Error != nil {
				return fmt.Errorf("la vinculación falló (%s): %w", item.Event, item.Error)
			}
			return fmt.Errorf("la vinculación falló: %s", item.Event)
		}
	}
	if !paired {
		if err := ctx.Err(); err != nil {
			return err
		}
		return errors.New("la vinculación no se completó")
	}
	fmt.Fprintln(out, "\nVinculado. Sincronizando el historial inicial (Ctrl-C para cortar; el resto llega con `serve`)...")
	c.lastSync.Store(time.Now().UnixNano())
	const idle, maxWait = 25 * time.Second, 5 * time.Minute
	deadline := time.Now().Add(maxWait)
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			fmt.Fprintf(out, "Cortado. Mensajes guardados: %d\n", c.synced.Load())
			return nil
		case now := <-tick.C:
			if now.Sub(time.Unix(0, c.lastSync.Load())) > idle || now.After(deadline) {
				fmt.Fprintf(out, "Listo. Mensajes guardados: %d\n", c.synced.Load())
				return nil
			}
		}
	}
}

// SendText envía un mensaje de texto y lo guarda en la base local.
func (c *Client) SendText(ctx context.Context, jid, text string) (string, error) {
	if !c.Linked() {
		return "", ErrNotLinked
	}
	if !c.cli.IsConnected() || !c.cli.IsLoggedIn() {
		return "", ErrNotConnected
	}
	to, err := types.ParseJID(jid)
	if err != nil {
		return "", fmt.Errorf("JID inválido: %w", err)
	}
	switch to.Server {
	case types.DefaultUserServer, types.GroupServer, types.HiddenUserServer:
	default:
		return "", fmt.Errorf("tipo de destinatario no soportado: %s", to.Server)
	}
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	resp, err := c.cli.SendMessage(ctx, to, &waE2E.Message{Conversation: proto.String(text)})
	if err != nil {
		return "", err
	}
	// WhatsApp no nos reenvía nuestros propios envíos: los guardamos acá.
	dbctx, dbcancel := context.WithTimeout(context.Background(), dbTimeout)
	defer dbcancel()
	if err := c.st.UpsertMessages(dbctx, []store.Message{{
		ID: resp.ID, ChatJID: to.String(), SenderJID: c.ownJID(), FromMe: true,
		TS: resp.Timestamp, Text: text, Kind: "text",
	}}); err != nil {
		c.log.Warnf("mensaje enviado pero no guardado localmente: %v", err)
	}
	return resp.ID, nil
}

func (c *Client) ownJID() string {
	if id := c.cli.Store.ID; id != nil {
		return id.ToNonAD().String()
	}
	return ""
}

// canon normaliza un JID: sin dispositivo y, si es un LID con teléfono
// conocido, como número de teléfono.
func (c *Client) canon(ctx context.Context, j types.JID) types.JID {
	j = j.ToNonAD()
	if j.Server == types.HiddenUserServer {
		if pn, err := c.cli.Store.LIDs.GetPNForLID(ctx, j); err == nil && !pn.IsEmpty() {
			return pn.ToNonAD()
		}
	}
	return j
}

func isPN(j types.JID) bool { return !j.IsEmpty() && j.Server == types.DefaultUserServer }

func storable(j types.JID) bool {
	switch j.Server {
	case types.DefaultUserServer, types.GroupServer, types.HiddenUserServer:
		return j.User != ""
	}
	return false
}

func (c *Client) handle(raw any) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()
	switch evt := raw.(type) {
	case *events.Message:
		c.onMessage(ctx, evt)
	case *events.HistorySync:
		c.onHistory(ctx, evt)
	case *events.Connected:
		go c.syncContacts()
		go c.syncGroups()
	case *events.AppStateSyncComplete:
		// La agenda llega por app state, después de conectar: recién acá
		// están los nombres de los contactos. Solo lee la base local.
		c.lastSync.Store(time.Now().UnixNano())
		go c.syncContacts()
	case *events.PushName:
		c.saveContact(ctx, evt.JID, store.Contact{PushName: evt.NewPushName})
	case *events.Contact:
		if evt.Action != nil {
			c.saveContact(ctx, evt.JID, store.Contact{FullName: evt.Action.GetFullName()})
		}
	case *events.JoinedGroup:
		c.saveGroup(ctx, evt.JID, evt.GroupName.Name)
	case *events.GroupInfo:
		if evt.Name != nil {
			c.saveGroup(ctx, evt.JID, evt.Name.Name)
		}
	case *events.LoggedOut:
		c.log.Errorf("WhatsApp cerró la sesión de este dispositivo; corré `wa-mcp login` para vincular de nuevo")
	}
}

func (c *Client) saveContact(ctx context.Context, j types.JID, ct store.Contact) {
	j = c.canon(ctx, j)
	if !storable(j) || j.Server == types.GroupServer {
		return
	}
	ct.JID = j.String()
	if isPN(j) {
		ct.Phone = j.User
	}
	if err := c.st.UpsertContact(ctx, ct); err != nil {
		c.log.Warnf("no pude guardar un contacto: %v", err)
	}
}

func (c *Client) saveGroup(ctx context.Context, j types.JID, name string) {
	if j.Server != types.GroupServer {
		return
	}
	if err := c.st.UpsertChat(ctx, store.Chat{JID: j.ToNonAD().String(), Name: name, IsGroup: true}); err != nil {
		c.log.Warnf("no pude guardar un grupo: %v", err)
	}
}

// resolve devuelve el chat y el remitente canónicos de un mensaje.
// ok=false: el chat no es de un tipo que guardemos (estados, canales).
func (c *Client) resolve(ctx context.Context, info types.MessageInfo) (chat, sender string, ok bool) {
	cj := info.Chat.ToNonAD()
	sj := info.Sender.ToNonAD()
	if sj.Server == types.HiddenUserServer && isPN(info.SenderAlt) {
		sj = info.SenderAlt.ToNonAD()
	}
	if cj.Server == types.HiddenUserServer {
		switch {
		case !info.IsFromMe && isPN(info.SenderAlt):
			cj = info.SenderAlt.ToNonAD()
		case info.IsFromMe && isPN(info.RecipientAlt):
			cj = info.RecipientAlt.ToNonAD()
		}
	}
	cj, sj = c.canon(ctx, cj), c.canon(ctx, sj)
	if !storable(cj) {
		return "", "", false
	}
	if info.IsFromMe {
		return cj.String(), c.ownJID(), true
	}
	return cj.String(), sj.String(), true
}

// convert arma el mensaje a guardar. ok=false: no se guarda.
func (c *Client) convert(ctx context.Context, evt *events.Message) (store.Message, bool) {
	if evt.Info.ID == "" {
		return store.Message{}, false
	}
	text, kind, ok := extract(evt.Message)
	if !ok {
		return store.Message{}, false
	}
	chat, sender, ok := c.resolve(ctx, evt.Info)
	if !ok {
		return store.Message{}, false
	}
	return store.Message{
		ID: evt.Info.ID, ChatJID: chat, SenderJID: sender, FromMe: evt.Info.IsFromMe,
		TS: evt.Info.Timestamp, Text: text, Kind: kind,
	}, true
}

func (c *Client) onMessage(ctx context.Context, evt *events.Message) {
	// Ediciones y borrados llegan como mensajes de protocolo.
	if pm := evt.Message.GetProtocolMessage(); pm != nil {
		target := pm.GetKey().GetID()
		chat, _, ok := c.resolve(ctx, evt.Info)
		if !ok || target == "" {
			return
		}
		var err error
		switch pm.GetType() {
		case waE2E.ProtocolMessage_REVOKE:
			err = c.st.DeleteMessage(ctx, chat, target)
		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			if text, _, ok := extract(pm.GetEditedMessage()); ok {
				err = c.st.UpdateMessageText(ctx, chat, target, text)
			}
		}
		if err != nil {
			c.log.Warnf("no pude aplicar una edición o borrado: %v", err)
		}
		return
	}

	m, ok := c.convert(ctx, evt)
	if !ok {
		return
	}
	if err := c.st.UpsertMessages(ctx, []store.Message{m}); err != nil {
		c.log.Warnf("no pude guardar un mensaje: %v", err)
		return
	}
	c.synced.Add(1)
	if !m.FromMe && evt.Info.PushName != "" {
		if s, err := types.ParseJID(m.SenderJID); err == nil {
			c.saveContact(ctx, s, store.Contact{PushName: evt.Info.PushName})
		}
	}
}

func (c *Client) onHistory(ctx context.Context, evt *events.HistorySync) {
	c.lastSync.Store(time.Now().UnixNano())
	for _, pn := range evt.Data.GetPushnames() {
		if j, err := types.ParseJID(pn.GetID()); err == nil && pn.GetPushname() != "" {
			c.saveContact(ctx, j, store.Contact{PushName: pn.GetPushname()})
		}
	}
	for _, conv := range evt.Data.GetConversations() {
		chatJID, err := types.ParseJID(conv.GetID())
		if err != nil {
			continue
		}
		if chatJID.Server == types.GroupServer && conv.GetName() != "" {
			c.saveGroup(ctx, chatJID, conv.GetName())
		}
		var batch []store.Message
		for _, hm := range conv.GetMessages() {
			parsed, err := c.cli.ParseWebMessage(chatJID, hm.GetMessage())
			if err != nil {
				continue
			}
			if m, ok := c.convert(ctx, parsed); ok {
				batch = append(batch, m)
			}
		}
		if err := c.st.UpsertMessages(ctx, batch); err != nil {
			c.log.Warnf("no pude guardar el historial de un chat: %v", err)
			continue
		}
		c.synced.Add(int64(len(batch)))
	}
	c.lastSync.Store(time.Now().UnixNano())
}

// syncContacts copia la agenda de whatsmeow a la base local. No usa la red.
func (c *Client) syncContacts() {
	if !c.syncingContacts.CompareAndSwap(false, true) {
		return
	}
	defer c.syncingContacts.Store(false)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	contacts, err := c.cli.Store.Contacts.GetAllContacts(ctx)
	if err != nil {
		c.log.Warnf("no pude leer la agenda: %v", err)
		return
	}
	for j, info := range contacts {
		name := info.FullName
		if name == "" {
			name = info.BusinessName
		}
		c.saveContact(ctx, j, store.Contact{FullName: name, PushName: info.PushName})
	}
}

// syncGroups pide a WhatsApp los grupos y guarda sus nombres. Se llama
// una vez por conexión.
func (c *Client) syncGroups() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	groups, err := c.cli.GetJoinedGroups(ctx)
	if err != nil {
		c.log.Warnf("no pude leer los grupos: %v", err)
		return
	}
	for _, g := range groups {
		c.saveGroup(ctx, g.JID, g.GroupName.Name)
	}
}
