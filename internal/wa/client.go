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

	"github.com/obsidis/o-whatsapp-mcp/internal/store"
)

var (
	ErrAlreadyLinked = errors.New("a WhatsApp session is already linked")
	ErrNotLinked     = errors.New("no WhatsApp session is linked: run `wa-mcp login`")
	ErrNotConnected  = errors.New("not connected to WhatsApp right now")
)

const (
	dbTimeout   = 30 * time.Second
	sendTimeout = 30 * time.Second
)

// lidLookup traduce entre las dos formas de un mismo usuario: número de
// teléfono y LID (el identificador que usa WhatsApp cuando no expone el
// número). Lo implementa el almacén de whatsmeow.
type lidLookup interface {
	GetPNForLID(ctx context.Context, lid types.JID) (types.JID, error)
	GetLIDForPN(ctx context.Context, pn types.JID) (types.JID, error)
}

type Client struct {
	lids      lidLookup // nil: sin equivalencias conocidas
	cli       *whatsmeow.Client
	container *sqlstore.Container
	st        *store.Store
	log       waLog.Logger

	lastSync atomic.Int64 // unix nano del último evento de sincronización
	synced   atomic.Int64 // mensajes guardados en esta ejecución

	syncingContacts atomic.Bool

	// mediaKinds: tipos de adjunto que se van a convertir. De los demás
	// no se guarda cómo bajarlos. Se fija antes de conectar.
	mediaKinds map[string]bool
}

// SetMediaKinds fija de qué tipos de adjunto ("audio", "image") se guardan
// los datos de descarga. Sin llamarlo no se guarda ninguno. Hay que
// llamarlo antes de Connect.
func (c *Client) SetMediaKinds(kinds []string) {
	m := map[string]bool{}
	for _, k := range kinds {
		m[k] = true
	}
	c.mediaKinds = m
}

// Open abre la sesión de whatsmeow (sin conectar todavía).
func Open(ctx context.Context, sessionDSN string, st *store.Store, logOut io.Writer) (*Client, error) {
	logger := newLogger(logOut, "wa")
	wastore.SetOSInfo("wa-mcp", [3]uint32{0, 1, 0})
	container, err := sqlstore.New(ctx, "sqlite", sessionDSN, logger.Sub("db"))
	if err != nil {
		return nil, fmt.Errorf("cannot open the session database: %w", err)
	}
	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		container.Close()
		return nil, fmt.Errorf("cannot read the device: %w", err)
	}
	c := &Client{container: container, st: st, log: logger}
	c.cli = whatsmeow.NewClient(device, logger.Sub("client"))
	c.lids = device.LIDs
	c.cli.AddEventHandler(c.handle)
	return c, nil
}

// Linked informa si ya se vinculó un dispositivo.
func (c *Client) Linked() bool { return c.cli != nil && c.cli.Store.ID != nil }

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
			fmt.Fprintln(out, "\nScan this code from WhatsApp > Linked devices > Link a device:")
			qrterminal.GenerateHalfBlock(item.Code, qrterminal.L, out)
		case "success":
			paired = true
		default:
			if item.Error != nil {
				return fmt.Errorf("linking failed (%s): %w", item.Event, item.Error)
			}
			return fmt.Errorf("linking failed: %s", item.Event)
		}
	}
	if !paired {
		if err := ctx.Err(); err != nil {
			return err
		}
		return errors.New("linking did not complete")
	}
	fmt.Fprintln(out, "\nLinked. Syncing the initial history (Ctrl-C to stop; the rest arrives with `serve`)...")
	c.lastSync.Store(time.Now().UnixNano())
	const idle, maxWait = 25 * time.Second, 5 * time.Minute
	deadline := time.Now().Add(maxWait)
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			fmt.Fprintf(out, "Stopped. Messages stored: %d\n", c.synced.Load())
			return nil
		case now := <-tick.C:
			if now.Sub(time.Unix(0, c.lastSync.Load())) > idle || now.After(deadline) {
				fmt.Fprintf(out, "Done. Messages stored: %d\n", c.synced.Load())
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
		return "", fmt.Errorf("invalid JID: %w", err)
	}
	switch to.Server {
	case types.DefaultUserServer, types.GroupServer, types.HiddenUserServer:
	default:
		return "", fmt.Errorf("unsupported recipient type: %s", to.Server)
	}
	if c.blocked(ctx, to) {
		return "", errors.New("that chat is on the blocklist")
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
		c.log.Warnf("message sent but not stored locally: %v", err)
	}
	return resp.ID, nil
}

// MarkRead le avisa a WhatsApp que el usuario leyó esos mensajes. Los
// recibos se mandan agrupados por remitente, como exige el protocolo.
func (c *Client) MarkRead(ctx context.Context, chatJID string, msgs []store.UnansweredRef) error {
	if !c.Linked() {
		return ErrNotLinked
	}
	if !c.cli.IsConnected() || !c.cli.IsLoggedIn() {
		return ErrNotConnected
	}
	chat, err := types.ParseJID(chatJID)
	if err != nil {
		return fmt.Errorf("invalid JID: %w", err)
	}
	switch chat.Server {
	case types.DefaultUserServer, types.GroupServer, types.HiddenUserServer:
	default:
		return fmt.Errorf("unsupported chat type: %s", chat.Server)
	}
	if c.blocked(ctx, chat) {
		return errors.New("that chat is on the blocklist")
	}
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	// whatsmeow decide el tipo de aviso con el ajuste de privacidad que
	// tiene en memoria. Se vuelve a pedir para no usar uno viejo si el
	// usuario lo cambió en el teléfono con la sesión abierta.
	if _, err := c.cli.TryFetchPrivacySettings(ctx, true); err != nil {
		c.log.Warnf("could not refresh privacy settings: %v", err)
	}
	to := c.receiptTarget(ctx, chat)
	for _, group := range groupBySender(chat, msgs) {
		if err := c.cli.MarkRead(ctx, group.ids, time.Now(), to, group.sender); err != nil {
			return err
		}
	}
	return nil
}

type readGroup struct {
	sender types.JID
	ids    []types.MessageID
}

// receiptTarget devuelve a dónde mandar el aviso de lectura de un chat:
// el identificador con el que llegaron sus mensajes, si se conoce y no es
// el mismo con el que se guarda.
func (c *Client) receiptTarget(ctx context.Context, chat types.JID) types.JID {
	if chat.Server != types.DefaultUserServer && chat.Server != types.HiddenUserServer {
		return chat
	}
	addr, err := c.st.ChatAddr(ctx, chat.String())
	if err != nil || addr == "" {
		return chat
	}
	j, err := types.ParseJID(addr)
	if err != nil || (j.Server != types.DefaultUserServer && j.Server != types.HiddenUserServer) {
		return chat
	}
	return j.ToNonAD()
}

// ReadReceiptsHidden dice si el usuario apagó las confirmaciones de
// lectura en la privacidad de WhatsApp. En ese caso MarkRead solo marca
// el chat como leído en sus propios dispositivos.
func (c *Client) ReadReceiptsHidden(ctx context.Context) bool {
	if !c.Linked() || !c.cli.IsConnected() {
		return false
	}
	return c.cli.GetPrivacySettings(ctx).ReadReceipts == types.PrivacySettingNone
}

// groupBySender arma un grupo de ids por remitente, en orden de
// aparición. En un chat directo el remitente es el propio chat.
func groupBySender(chat types.JID, msgs []store.UnansweredRef) []readGroup {
	var out []readGroup
	index := map[string]int{}
	for _, m := range msgs {
		sender := chat
		if chat.Server == types.GroupServer {
			s, err := types.ParseJID(m.SenderJID)
			if err != nil || s.IsEmpty() {
				continue
			}
			sender = s.ToNonAD()
		}
		key := sender.String()
		i, ok := index[key]
		if !ok {
			i = len(out)
			index[key] = i
			out = append(out, readGroup{sender: sender})
		}
		out[i].ids = append(out[i].ids, m.ID)
	}
	return out
}

func (c *Client) ownJID() string {
	if c.cli == nil {
		return ""
	}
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
		if pn := c.alt(ctx, j); !pn.IsEmpty() {
			return pn
		}
	}
	return j
}

// alt devuelve la otra forma del mismo usuario (teléfono <-> LID), o un
// JID vacío si WhatsApp todavía no nos dio esa equivalencia.
func (c *Client) alt(ctx context.Context, j types.JID) types.JID {
	if c.lids == nil {
		return types.JID{}
	}
	j = j.ToNonAD()
	var other types.JID
	var err error
	switch j.Server {
	case types.HiddenUserServer:
		other, err = c.lids.GetPNForLID(ctx, j)
	case types.DefaultUserServer:
		other, err = c.lids.GetLIDForPN(ctx, j)
	}
	if err != nil || other.IsEmpty() {
		return types.JID{}
	}
	return other.ToNonAD()
}

// blocked informa si el chat está excluido bajo cualquiera de sus dos
// formas (teléfono o LID).
func (c *Client) blocked(ctx context.Context, j types.JID) bool {
	j = j.ToNonAD()
	if c.st.Blocked(j.String()) {
		return true
	}
	if o := c.alt(ctx, j); !o.IsEmpty() {
		return c.st.Blocked(o.String())
	}
	return false
}

// ExpandJIDs agrega a cada usuario su otra forma conocida (teléfono o
// LID), para que la lista de excluidos cubra las dos.
func (c *Client) ExpandJIDs(ctx context.Context, jids []string) []string {
	out := append([]string(nil), jids...)
	for _, s := range jids {
		j, err := types.ParseJID(s)
		if err != nil {
			continue
		}
		if o := c.alt(ctx, j); !o.IsEmpty() {
			out = append(out, o.String())
		}
	}
	return out
}

// forms devuelve un JID y, si se conoce, la otra forma del mismo usuario.
func (c *Client) forms(ctx context.Context, jid string) []string {
	out := []string{jid}
	if j, err := types.ParseJID(jid); err == nil {
		if o := c.alt(ctx, j); !o.IsEmpty() && o.String() != jid {
			out = append(out, o.String())
		}
	}
	return out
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
		c.onHistory(evt)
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
		c.log.Errorf("WhatsApp logged this device out; run `wa-mcp login` to link it again")
	}
}

func (c *Client) saveContact(ctx context.Context, j types.JID, ct store.Contact) {
	c.putContact(ctx, j, ct, c.st.UpsertContact)
}

func (c *Client) putContact(ctx context.Context, j types.JID, ct store.Contact, put func(context.Context, store.Contact) error) {
	j = c.canon(ctx, j)
	if !storable(j) || j.Server == types.GroupServer || c.blocked(ctx, j) {
		return
	}
	ct.PushName, ct.FullName = clipName(ct.PushName), clipName(ct.FullName)
	ct.JID = j.String()
	if isPN(j) {
		ct.Phone = j.User
	}
	if err := put(ctx, ct); err != nil {
		c.log.Warnf("could not store a contact: %v", err)
	}
}

func (c *Client) saveGroup(ctx context.Context, j types.JID, name string) {
	if j.Server != types.GroupServer || c.st.Blocked(j.ToNonAD().String()) {
		return
	}
	if err := c.st.UpsertChat(ctx, store.Chat{JID: j.ToNonAD().String(), Name: clipName(name), IsGroup: true}); err != nil {
		c.log.Warnf("could not store a group: %v", err)
	}
}

// resolve devuelve el chat y el remitente canónicos de un mensaje.
// ok=false: el chat no es de un tipo que guardemos (estados, canales) o
// está en la lista de excluidos.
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
	if !storable(cj) || c.blocked(ctx, cj) {
		return "", "", false
	}
	if info.IsFromMe {
		return cj.String(), c.ownJID(), true
	}
	// Los avisos de lectura tienen que ir al identificador con el que
	// llegó el chat, que puede ser el LID aunque se guarde por teléfono.
	if orig := info.Chat.ToNonAD(); orig.Server == types.HiddenUserServer || orig.Server == types.DefaultUserServer {
		if err := c.st.SetChatAddr(ctx, cj.String(), orig.String()); err != nil {
			c.log.Warnf("could not store a chat address: %v", err)
		}
	}
	return cj.String(), sj.String(), true
}

// convert arma el mensaje a guardar. ok=false: no se guarda. chatExpires
// indica que el historial informó el chat como temporal.
func (c *Client) convert(ctx context.Context, evt *events.Message, chatExpires bool) (store.Message, bool) {
	if evt.Info.ID == "" || len(evt.Info.ID) > maxIDBytes {
		return store.Message{}, false
	}
	text, kind, ok := extract(evt.Message)
	if !ok {
		return store.Message{}, false
	}
	// Lo que el remitente marcó para ver una vez o para que desaparezca
	// no se guarda: queda solo la constancia de que hubo un mensaje.
	// WhatsApp los marca de varias formas, con envoltorio o sin él, y el
	// historial además informa el plazo aparte: se miran todas.
	var media *store.MediaRef
	protected := true
	switch {
	case evt.IsViewOnce || viewOnce(evt.Message):
		text, kind = "[view-once message, content not stored]", "other"
	case evt.IsEphemeral || chatExpires || expires(evt.Message) || evt.SourceWebMsg.GetEphemeralDuration() > 0:
		text, kind = "[disappearing message, content not stored]", "other"
	default:
		protected = false
		// Solo para mensajes comunes, y solo de los tipos que se van a
		// convertir: del resto no se guarda cómo bajar el adjunto.
		if r := mediaRef(evt.Message); r != nil && c.mediaKinds[r.Kind] && r.DirectPath != "" &&
			len(r.DirectPath) <= maxDirectPath && len(r.MediaKey) == mediaKeyLen {
			media = r
		}
	}
	chat, sender, ok := c.resolve(ctx, evt.Info)
	if !ok {
		return store.Message{}, false
	}
	return store.Message{
		ID: evt.Info.ID, ChatJID: chat, SenderJID: sender, FromMe: evt.Info.IsFromMe,
		TS: evt.Info.Timestamp, Text: text, Kind: kind, Media: media, Protected: protected,
	}, true
}

func (c *Client) onMessage(ctx context.Context, evt *events.Message) {
	// Ediciones y borrados llegan como mensajes de protocolo.
	if pm := evt.Message.GetProtocolMessage(); pm != nil {
		// Solo valen sobre mensajes del mismo remitente: nadie puede
		// editar ni borrar lo que escribió otro.
		target := pm.GetKey().GetID()
		chat, sender, ok := c.resolve(ctx, evt.Info)
		if !ok || target == "" {
			return
		}
		// El mensaje pudo guardarse bajo la otra forma del mismo usuario
		// (teléfono o LID) si la equivalencia llegó después: se prueban
		// las dos, siempre con el mismo autor.
		apply := func(do func(chat, sender string) error) {
			for _, ch := range c.forms(ctx, chat) {
				for _, sn := range c.forms(ctx, sender) {
					if err := do(ch, sn); err != nil {
						c.log.Warnf("could not apply an edit or deletion: %v", err)
						return
					}
				}
			}
		}
		switch pm.GetType() {
		case waE2E.ProtocolMessage_REVOKE:
			apply(func(ch, sn string) error { return c.st.DeleteMessage(ctx, ch, target, sn) })
		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			edited := pm.GetEditedMessage()
			hidden := evt.IsEphemeral || evt.IsViewOnce || expires(edited) || viewOnce(edited)
			if text, _, ok := extract(edited); ok && !hidden {
				apply(func(ch, sn string) error { return c.st.UpdateMessageText(ctx, ch, target, sn, text) })
			}
		}
		return
	}

	m, ok := c.convert(ctx, evt, false)
	if !ok {
		return
	}
	if err := c.st.UpsertMessages(ctx, []store.Message{m}); err != nil {
		c.log.Warnf("could not store a message: %v", err)
		return
	}
	c.synced.Add(1)
	if !m.FromMe && evt.Info.PushName != "" {
		if s, err := types.ParseJID(m.SenderJID); err == nil {
			c.saveContact(ctx, s, store.Contact{PushName: evt.Info.PushName})
		}
	}
}

func (c *Client) onHistory(evt *events.HistorySync) {
	c.lastSync.Store(time.Now().UnixNano())
	// Un plazo por tanda: un historial grande no puede agotar un único
	// plazo y perder en silencio todo lo que viene después.
	step := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.Background(), dbTimeout)
	}
	ctx, cancel := step()
	for _, pn := range evt.Data.GetPushnames() {
		if j, err := types.ParseJID(pn.GetID()); err == nil && pn.GetPushname() != "" {
			c.saveContact(ctx, j, store.Contact{PushName: pn.GetPushname()})
		}
	}
	cancel()
	for _, conv := range evt.Data.GetConversations() {
		chatJID, err := types.ParseJID(conv.GetID())
		if err != nil {
			continue
		}
		ctx, cancel := step()
		if chatJID.Server == types.GroupServer && conv.GetName() != "" && !c.blocked(ctx, chatJID) {
			c.saveGroup(ctx, chatJID, conv.GetName())
		}
		var batch []store.Message
		for _, hm := range conv.GetMessages() {
			parsed, err := c.cli.ParseWebMessage(chatJID, hm.GetMessage())
			if err != nil {
				continue
			}
			if m, ok := c.convert(ctx, parsed, conv.GetEphemeralExpiration() > 0); ok {
				batch = append(batch, m)
			}
		}
		if err := c.st.UpsertMessages(ctx, batch); err != nil {
			c.log.Warnf("could not store the history of a chat: %v", err)
		} else {
			c.synced.Add(int64(len(batch)))
		}
		cancel()
		c.lastSync.Store(time.Now().UnixNano())
	}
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
		c.log.Warnf("could not read the address book: %v", err)
		return
	}
	for j, info := range contacts {
		// FullName es lo que el usuario guardó en su agenda. El nombre de
		// empresa lo elige la otra parte: va con los nombres no confiables.
		push := info.PushName
		if push == "" {
			push = info.BusinessName
		}
		c.putContact(ctx, j, store.Contact{FullName: info.FullName, PushName: push}, c.st.SyncAddressBookContact)
	}
}

// syncGroups pide a WhatsApp los grupos y guarda sus nombres. Se llama
// una vez por conexión.
func (c *Client) syncGroups() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	groups, err := c.cli.GetJoinedGroups(ctx)
	if err != nil {
		c.log.Warnf("could not read the groups: %v", err)
		return
	}
	for _, g := range groups {
		c.saveGroup(ctx, g.JID, g.GroupName.Name)
	}
}
