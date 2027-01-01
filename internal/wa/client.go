// Package wa connects to WhatsApp as a linked device (whatsmeow),
// writes the events to the message database and sends texts.
// It is the only package that opens network connections, and only to WhatsApp.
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

// lidLookup translates between the two forms of the same user: phone
// number and LID (the identifier WhatsApp uses when it does not expose
// the number). The whatsmeow store implements it.
type lidLookup interface {
	GetPNForLID(ctx context.Context, lid types.JID) (types.JID, error)
	GetLIDForPN(ctx context.Context, pn types.JID) (types.JID, error)
}

type Client struct {
	lids      lidLookup // nil: no known mappings
	cli       *whatsmeow.Client
	container *sqlstore.Container
	st        *store.Store
	log       waLog.Logger

	lastSync atomic.Int64 // unix nano of the last sync event
	synced   atomic.Int64 // messages stored in this run

	syncingContacts atomic.Bool

	// mediaKinds: attachment kinds that will be converted. For the others,
	// how to download them is not stored. Set before connecting.
	mediaKinds map[string]bool
}

// SetMediaKinds sets which attachment kinds ("audio", "image") have their
// download data stored. Without calling it, none is stored. It must be
// called before Connect.
func (c *Client) SetMediaKinds(kinds []string) {
	m := map[string]bool{}
	for _, k := range kinds {
		m[k] = true
	}
	c.mediaKinds = m
}

// Open opens the whatsmeow session (without connecting yet).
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

// Linked reports whether a device is already linked.
func (c *Client) Linked() bool { return c.cli != nil && c.cli.Store.ID != nil }

// Connect opens the connection to WhatsApp. It requires a linked session,
// so it never triggers a QR from `serve`.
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

// Login shows the QR on out, waits for the linking and lets the initial
// history sync run until it settles.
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

// SendText sends a text message and stores it in the local database.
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
	// WhatsApp does not echo our own sends back to us: we store them here.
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

// MarkRead tells WhatsApp that the user read those messages. Receipts
// are sent grouped by sender, as the protocol requires.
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
	// whatsmeow picks the receipt type from the privacy setting it holds
	// in memory. It is fetched again so a stale one is not used if the
	// user changed it on the phone while the session was open.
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

// receiptTarget returns where to send the read receipt of a chat: the
// identifier its messages arrived with, if it is known and differs from
// the one the chat is stored under.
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

// ReadReceiptsHidden reports whether the user turned off read receipts
// in WhatsApp's privacy settings. In that case MarkRead only marks the
// chat as read on the user's own devices.
func (c *Client) ReadReceiptsHidden(ctx context.Context) bool {
	if !c.Linked() || !c.cli.IsConnected() {
		return false
	}
	return c.cli.GetPrivacySettings(ctx).ReadReceipts == types.PrivacySettingNone
}

// groupBySender builds one group of ids per sender, in order of
// appearance. In a direct chat the sender is the chat itself.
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

// canon normalizes a JID: without device and, if it is a LID with a
// known phone, as a phone number.
func (c *Client) canon(ctx context.Context, j types.JID) types.JID {
	j = j.ToNonAD()
	if j.Server == types.HiddenUserServer {
		if pn := c.alt(ctx, j); !pn.IsEmpty() {
			return pn
		}
	}
	return j
}

// alt returns the other form of the same user (phone <-> LID), or an
// empty JID if WhatsApp has not given us that mapping yet.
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

// blocked reports whether the chat is excluded under either of its two
// forms (phone or LID).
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

// ExpandJIDs adds to each user its other known form (phone or LID), so
// the blocklist covers both.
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

// forms returns a JID and, if known, the other form of the same user.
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
		// The address book arrives through app state, after connecting: only
		// now are the contact names there. It only reads the local database.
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

// resolve returns the canonical chat and sender of a message.
// ok=false: the chat is not of a kind we store (statuses, channels) or
// it is on the blocklist.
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
	// Read receipts must go to the identifier the chat arrived with,
	// which can be the LID even if it is stored by phone.
	if orig := info.Chat.ToNonAD(); orig.Server == types.HiddenUserServer || orig.Server == types.DefaultUserServer {
		if err := c.st.SetChatAddr(ctx, cj.String(), orig.String()); err != nil {
			c.log.Warnf("could not store a chat address: %v", err)
		}
	}
	return cj.String(), sj.String(), true
}

// convert builds the message to store. ok=false: it is not stored.
// chatExpires means the history reported the chat as disappearing.
func (c *Client) convert(ctx context.Context, evt *events.Message, chatExpires bool) (store.Message, bool) {
	if evt.Info.ID == "" || len(evt.Info.ID) > maxIDBytes {
		return store.Message{}, false
	}
	text, kind, ok := extract(evt.Message)
	if !ok {
		return store.Message{}, false
	}
	// What the sender marked as view once or as disappearing is not
	// stored: only the record that there was a message remains.
	// WhatsApp marks them in several ways, with a wrapper or without, and
	// the history also reports the timer separately: all are checked.
	var media *store.MediaRef
	protected := true
	switch {
	case evt.IsViewOnce || viewOnce(evt.Message):
		text, kind = "[view-once message, content not stored]", "other"
	case evt.IsEphemeral || chatExpires || expires(evt.Message) || evt.SourceWebMsg.GetEphemeralDuration() > 0:
		text, kind = "[disappearing message, content not stored]", "other"
	default:
		protected = false
		// Only for ordinary messages, and only for the kinds that will be
		// converted: for the rest, how to download the attachment is not stored.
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
	// Edits and deletions arrive as protocol messages.
	if pm := evt.Message.GetProtocolMessage(); pm != nil {
		// They only apply to messages from the same sender: nobody can
		// edit or delete what someone else wrote.
		target := pm.GetKey().GetID()
		chat, sender, ok := c.resolve(ctx, evt.Info)
		if !ok || target == "" {
			return
		}
		// The message may have been stored under the other form of the same
		// user (phone or LID) if the mapping arrived later: both are tried,
		// always with the same author.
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
	// One deadline per batch: a large history cannot use up a single
	// deadline and silently lose everything that comes after.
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

// syncContacts copies the whatsmeow address book to the local database. It does not use the network.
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
		// FullName is what the user saved in their address book. The business
		// name is chosen by the other party: it goes with the untrusted names.
		push := info.PushName
		if push == "" {
			push = info.BusinessName
		}
		c.putContact(ctx, j, store.Contact{FullName: info.FullName, PushName: push}, c.st.SyncAddressBookContact)
	}
}

// syncGroups asks WhatsApp for the groups and stores their names. It is
// called once per connection.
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
