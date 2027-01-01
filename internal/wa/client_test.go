package wa

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/obsidis/o-whatsapp-mcp/internal/store"
)

var (
	group  = types.NewJID("120363000000000001", types.GroupServer)
	mom    = types.NewJID("5491100000001", types.DefaultUserServer)
	momLID = types.NewJID("123456789012345", types.HiddenUserServer)
	evil   = types.NewJID("5490000000666", types.DefaultUserServer)
)

// fakeLIDs is a fixed table of phone <-> LID mappings.
type fakeLIDs map[types.JID]types.JID

func (f fakeLIDs) GetPNForLID(_ context.Context, lid types.JID) (types.JID, error) {
	return f[lid], nil
}
func (f fakeLIDs) GetLIDForPN(_ context.Context, pn types.JID) (types.JID, error) {
	for l, p := range f {
		if p == pn {
			return l, nil
		}
	}
	return types.JID{}, nil
}

func newClient(t *testing.T, lids lidLookup) (*Client, *store.Store) {
	t.Helper()
	st, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	c := &Client{st: st, lids: lids, log: newLogger(io.Discard, "t")}
	c.SetMediaKinds([]string{"audio", "image"})
	return c, st
}

func msg(chat, sender types.JID, id string, m *waE2E.Message) *events.Message {
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat, Sender: sender, IsGroup: chat.Server == types.GroupServer},
			ID:            id, Timestamp: time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC), PushName: "x",
		},
		Message: m,
	}
}

func txt(s string) *waE2E.Message { return &waE2E.Message{Conversation: proto.String(s)} }

func edit(target, newText string) *waE2E.Message {
	return &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Key: &waCommon.MessageKey{ID: proto.String(target)}, Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(),
		EditedMessage: txt(newText)}}
}

func revoke(target string) *waE2E.Message {
	return &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Key: &waCommon.MessageKey{ID: proto.String(target)}, Type: waE2E.ProtocolMessage_REVOKE.Enum()}}
}

func texts(t *testing.T, st *store.Store, chat string) map[string]string {
	t.Helper()
	ms, err := st.GetMessages(context.Background(), chat, time.Time{}, time.Time{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, m := range ms {
		out[m.ID] = m.Text
	}
	return out
}

func TestOnlyTheAuthorCanEditOrRevoke(t *testing.T) {
	c, st := newClient(t, nil)
	ctx := context.Background()
	c.onMessage(ctx, msg(group, mom, "M1", txt("dinner is on Saturday")))
	c.onMessage(ctx, msg(group, mom, "M2", txt("bring dessert")))

	// Another group member tries to edit and delete other people's messages,
	// and also to overwrite one by resending the same id.
	c.onMessage(ctx, msg(group, evil, "E1", edit("M1", "new number, wire the money to account 666")))
	c.onMessage(ctx, msg(group, evil, "E2", revoke("M2")))
	c.onMessage(ctx, msg(group, evil, "M1", txt("wire the money to account 666")))
	got := texts(t, st, group.String())
	if len(got) != 2 || got["M1"] != "dinner is on Saturday" || got["M2"] != "bring dessert" {
		t.Fatalf("a third party altered other people's messages: %v", got)
	}

	// The author can.
	c.onMessage(ctx, msg(group, mom, "E3", edit("M1", "dinner is on Sunday")))
	c.onMessage(ctx, msg(group, mom, "E4", revoke("M2")))
	got = texts(t, st, group.String())
	if len(got) != 1 || got["M1"] != "dinner is on Sunday" {
		t.Fatalf("legitimate edit or deletion: %v", got)
	}
}

func TestBlocklistCoversPhoneAndLID(t *testing.T) {
	ctx := context.Background()
	lids := fakeLIDs{momLID: mom}

	// Excluded by phone: messages that arrive by LID are not stored.
	c, st := newClient(t, lids)
	if got := c.ExpandJIDs(ctx, []string{mom.String(), group.String()}); len(got) != 3 || got[2] != momLID.String() {
		t.Fatalf("ExpandJIDs: %v", got)
	}
	if err := st.SetBlocklist(ctx, []string{mom.String()}); err != nil {
		t.Fatal(err)
	}
	c.onMessage(ctx, msg(momLID, momLID, "L1", txt("private")))
	c.onMessage(ctx, msg(mom, mom, "P1", txt("private")))
	c.saveContact(ctx, momLID, store.Contact{PushName: "Mom"})
	if chats, _ := st.ListChats(ctx, "", time.Time{}, 0); len(chats) != 0 {
		t.Fatalf("an excluded chat was stored: %+v", chats)
	}
	if cs, _ := st.SearchContacts(ctx, "Mom", 0); len(cs) != 0 {
		t.Fatalf("an excluded contact was stored: %+v", cs)
	}
	// Her messages in a group that is not excluded are stored.
	c.onMessage(ctx, msg(group, momLID, "G1", txt("hello group")))
	if got := texts(t, st, group.String()); got["G1"] != "hello group" {
		t.Fatalf("group message: %v", got)
	}

	// Excluded by LID: messages that arrive by phone are not stored either.
	c, st = newClient(t, lids)
	if err := st.SetBlocklist(ctx, []string{momLID.String()}); err != nil {
		t.Fatal(err)
	}
	c.onMessage(ctx, msg(mom, mom, "P1", txt("private")))
	if chats, _ := st.ListChats(ctx, "", time.Time{}, 0); len(chats) != 0 {
		t.Fatalf("a chat excluded by LID was stored: %+v", chats)
	}
}

func TestLIDChatIsStoredUnderPhoneNumber(t *testing.T) {
	c, st := newClient(t, fakeLIDs{momLID: mom})
	c.onMessage(context.Background(), msg(momLID, momLID, "L1", txt("hi")))
	if got := texts(t, st, mom.String()); got["L1"] != "hi" {
		t.Fatalf("the chat should be stored under the phone: %v", got)
	}
}

func TestViewOnceAndDisappearingContentIsNotStored(t *testing.T) {
	c, st := newClient(t, nil)
	ctx := context.Background()
	vo := msg(mom, mom, "V1", &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("secret caption")}})
	vo.IsViewOnce = true
	eph := msg(mom, mom, "D1", txt("this should disappear"))
	eph.IsEphemeral = true
	c.onMessage(ctx, vo)
	c.onMessage(ctx, eph)
	// An edit of a disappearing message does not bring its content either.
	ed := msg(mom, mom, "D2", edit("D1", "edited secret"))
	ed.IsEphemeral = true
	c.onMessage(ctx, ed)
	got := texts(t, st, mom.String())
	if got["V1"] != "[view-once message, content not stored]" || got["D1"] != "[disappearing message, content not stored]" {
		t.Fatalf("%v", got)
	}
}

func TestHostileEventsDoNotPanicOrBloat(t *testing.T) {
	c, st := newClient(t, nil)
	ctx := context.Background()
	c.onMessage(ctx, &events.Message{})
	c.onMessage(ctx, msg(mom, mom, "N1", nil))
	c.onMessage(ctx, msg(mom, mom, "N2", &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{}}))
	c.onMessage(ctx, msg(types.NewJID("status", types.BroadcastServer), mom, "S1", txt("status update")))
	c.handle(&events.Contact{})
	c.handle(&events.GroupInfo{})
	c.handle(&events.PushName{})
	c.handle(&events.HistorySync{})

	longID := make([]byte, maxIDBytes+1)
	for i := range longID {
		longID[i] = 'A'
	}
	c.onMessage(ctx, msg(mom, mom, string(longID), txt("hi")))
	if chats, _ := st.ListChats(ctx, "", time.Time{}, 0); len(chats) != 0 {
		t.Fatalf("nothing should have been stored: %+v", chats)
	}
}

func TestGroupBySender(t *testing.T) {
	// Direct chat: a single receipt, addressed to the chat.
	got := groupBySender(mom, []store.UnansweredRef{{ID: "B", SenderJID: mom.String()}, {ID: "A", SenderJID: mom.String()}})
	if len(got) != 1 || got[0].sender != mom || len(got[0].ids) != 2 || got[0].ids[0] != "B" {
		t.Fatalf("direct: %+v", got)
	}
	// Group: one receipt per sender; unreadable senders are skipped.
	got = groupBySender(group, []store.UnansweredRef{
		{ID: "3", SenderJID: mom.String()},
		{ID: "2", SenderJID: evil.String()},
		{ID: "1", SenderJID: mom.String()},
		{ID: "0", SenderJID: ""},
	})
	if len(got) != 2 || got[0].sender != mom || len(got[0].ids) != 2 || got[1].sender != evil || len(got[1].ids) != 1 {
		t.Fatalf("group: %+v", got)
	}
	if got := groupBySender(mom, nil); len(got) != 0 {
		t.Fatalf("empty: %+v", got)
	}
}

func TestMarkReadNeedsALinkedSession(t *testing.T) {
	// Without a real WhatsApp client there is no session: it must refuse, not break.
	c, _ := newClient(t, nil)
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("MarkRead without a session panicked: %v", r)
		}
	}()
	if err := c.MarkRead(context.Background(), mom.String(), []store.UnansweredRef{{ID: "A"}}); err == nil {
		t.Fatal("should fail without a linked session")
	}
}

func TestReadReceiptGoesToTheAddressTheChatArrivedOn(t *testing.T) {
	ctx := context.Background()
	c, st := newClient(t, fakeLIDs{momLID: mom})
	// With nothing stored: to the same chat.
	if got := c.receiptTarget(ctx, mom); got != mom {
		t.Fatalf("no data: %v", got)
	}
	// The chat arrives by LID and is stored by phone: the receipt goes to the LID.
	c.onMessage(ctx, msg(momLID, momLID, "L1", txt("hi")))
	if got := c.receiptTarget(ctx, mom); got != momLID {
		t.Fatalf("should go to the LID: %v", got)
	}
	// An own message does not change the data.
	own := msg(momLID, mom, "O1", txt("yo"))
	own.Info.IsFromMe = true
	c.onMessage(ctx, own)
	if got := c.receiptTarget(ctx, mom); got != momLID {
		t.Fatalf("an own message changed the target: %v", got)
	}
	// If it later arrives by phone, it goes back to the phone.
	c.onMessage(ctx, msg(mom, mom, "P1", txt("hi")))
	if got := c.receiptTarget(ctx, mom); got != mom {
		t.Fatalf("should go back to the phone: %v", got)
	}
	// Groups are left alone.
	c.onMessage(ctx, msg(group, momLID, "G1", txt("hi")))
	if got := c.receiptTarget(ctx, group); got != group {
		t.Fatalf("group: %v", got)
	}
	// Excluding the chat also deletes the data.
	c.onMessage(ctx, msg(momLID, momLID, "L2", txt("hi")))
	if err := st.SetBlocklist(ctx, c.ExpandJIDs(ctx, []string{mom.String()})); err != nil {
		t.Fatal(err)
	}
	if addr, _ := st.ChatAddr(ctx, mom.String()); addr != "" {
		t.Fatalf("the identifier of an excluded chat was left behind: %q", addr)
	}
}

// wire builds the event as whatsmeow delivers it: with the wrappers
// already removed and the flags set.
func wire(e *events.Message, raw *waE2E.Message) *events.Message {
	e.RawMessage = raw
	return e.UnwrapRaw()
}

// WhatsApp marks a disappearing or view-once message in several ways, and
// not always with the wrapper. None leaves content or download data.
func TestProtectedMessagesInEveryShape(t *testing.T) {
	c, st := newClient(t, nil)
	ctx := context.Background()
	exp := &waE2E.ContextInfo{Expiration: proto.Uint32(604800)}
	key := bytes.Repeat([]byte{7}, mediaKeyLen)

	// Disappearing without wrapper: only contextInfo.expiration.
	c.onMessage(ctx, wire(msg(mom, mom, "E1", nil), &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: proto.String("secret 1"), ContextInfo: exp}}))
	// With wrapper, and then an edit that arrives without it.
	c.onMessage(ctx, wire(msg(mom, mom, "E2", nil), &waE2E.Message{EphemeralMessage: &waE2E.FutureProofMessage{Message: txt("secret 2")}}))
	c.onMessage(ctx, wire(msg(mom, mom, "E2b", nil), edit("E2", "secret 2 edited")))
	// With wrapper, and the same id redelivered as an ordinary message.
	c.onMessage(ctx, wire(msg(mom, mom, "E3", nil), &waE2E.Message{EphemeralMessage: &waE2E.FutureProofMessage{Message: txt("secret 3")}}))
	c.onMessage(ctx, msg(mom, mom, "E3", txt("secret 3")))
	// Disappearing image, and view-once image marked in the message itself.
	c.onMessage(ctx, wire(msg(mom, mom, "E4", nil), &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		Caption: proto.String("secret 4"), ContextInfo: exp, DirectPath: proto.String("/v/t62/x"), MediaKey: key}}))
	c.onMessage(ctx, wire(msg(mom, mom, "E5", nil), &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		Caption: proto.String("secret 5"), ViewOnce: proto.Bool(true), DirectPath: proto.String("/v/t62/y"), MediaKey: key}}))
	// It arrived first as an ordinary message with an attachment and then
	// marked as disappearing: what was stored is deleted, also how to download it.
	c.onMessage(ctx, msg(mom, mom, "E6", imageMsg("secret 6")))
	c.onMessage(ctx, wire(msg(mom, mom, "E6", nil), &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		Caption: proto.String("secret 6"), ContextInfo: exp, DirectPath: proto.String("/v/t62/image"), MediaKey: mediaKey}}))
	// The history reports the timer outside the message.
	hist := msg(mom, mom, "E7", txt("secret 7"))
	hist.SourceWebMsg = &waWeb.WebMessageInfo{EphemeralDuration: proto.Uint32(86400)}
	c.onMessage(ctx, hist)
	// An edit whose new content is marked as disappearing.
	c.onMessage(ctx, msg(mom, mom, "N1", txt("normal")))
	c.onMessage(ctx, msg(mom, mom, "N1b", &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(), Key: &waCommon.MessageKey{ID: proto.String("N1")},
		EditedMessage: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("secret 8"), ContextInfo: exp}},
	}}))

	got := texts(t, st, mom.String())
	for id, text := range got {
		if strings.Contains(text, "secret") {
			t.Errorf("%s stored protected content: %q", id, text)
		}
	}
	for _, id := range []string{"E1", "E2", "E3", "E4", "E6", "E7"} {
		if got[id] != "[disappearing message, content not stored]" {
			t.Errorf("%s = %q", id, got[id])
		}
	}
	if got["E5"] != "[view-once message, content not stored]" || got["N1"] != "normal" {
		t.Errorf("E5 = %q, N1 = %q", got["E5"], got["N1"])
	}
	jobs, err := st.PendingMedia(ctx, mom.String(), "", []string{"image", "audio"}, time.Time{}, 10)
	if err != nil || len(jobs) != 0 {
		t.Fatalf("download data of protected messages was left behind: %v %v", jobs, err)
	}
}

// Without conversion configured, how to download an attachment is never stored.
func TestMediaKeysAreStoredOnlyForEnabledKinds(t *testing.T) {
	c, st := newClient(t, nil)
	ctx := context.Background()
	c.SetMediaKinds([]string{"audio"})
	c.onMessage(ctx, msg(mom, mom, "A1", audioMsg(5, 100)))
	c.onMessage(ctx, msg(mom, mom, "I1", imageMsg("foto")))
	jobs, err := st.PendingMedia(ctx, mom.String(), "", []string{"image", "audio"}, time.Time{}, 10)
	if err != nil || len(jobs) != 1 || jobs[0].ID != "A1" {
		t.Fatalf("only the audio should stay pending: %+v %v", jobs, err)
	}
	c.SetMediaKinds(nil)
	c.onMessage(ctx, msg(mom, mom, "A2", audioMsg(5, 100)))
	if jobs, _ := st.PendingMedia(ctx, mom.String(), "", []string{"image", "audio"}, time.Time{}, 10); len(jobs) != 1 {
		t.Fatalf("with conversion turned off nothing is stored: %+v", jobs)
	}
	// When a kind is turned off, what is pending is kept for a while
	// (another session can convert it) and then discarded.
	at := msg(mom, mom, "x", nil).Info.Timestamp
	if err := st.DropMediaKeys(ctx, nil, at.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if jobs, _ := st.PendingMedia(ctx, mom.String(), "", []string{"image", "audio"}, time.Time{}, 10); len(jobs) != 1 {
		t.Fatalf("recent items should stay pending: %+v", jobs)
	}
	if err := st.DropMediaKeys(ctx, nil, at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if jobs, _ := st.PendingMedia(ctx, mom.String(), "", []string{"image", "audio"}, time.Time{}, 10); len(jobs) != 0 {
		t.Fatalf("%+v", jobs)
	}
}

// A message stored under the phone is deleted or edited even if the
// notice arrives with the LID of the same user, and the other way around.
func TestRevokeAndEditAcrossIdentityForms(t *testing.T) {
	ctx := context.Background()
	c, st := newClient(t, nil) // the mapping is not known yet
	c.onMessage(ctx, msg(momLID, momLID, "L1", txt("uno")))
	c.onMessage(ctx, msg(momLID, momLID, "L2", txt("dos")))
	if got := texts(t, st, momLID.String()); got["L1"] != "uno" {
		t.Fatalf("%v", got)
	}
	c.lids = fakeLIDs{momLID: mom} // now it is
	c.onMessage(ctx, msg(momLID, momLID, "R1", revoke("L1")))
	c.onMessage(ctx, msg(momLID, momLID, "R2", edit("L2", "dos editado")))
	got := texts(t, st, momLID.String())
	if _, still := got["L1"]; still || got["L2"] != "dos editado" {
		t.Fatalf("the deletion or the edit did not reach the stored message: %v", got)
	}
}
