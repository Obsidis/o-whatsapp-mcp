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

// fakeLIDs es una tabla fija de equivalencias teléfono <-> LID.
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

	// Otro miembro del grupo intenta editar y borrar mensajes ajenos, y
	// también pisar uno reenviando el mismo id.
	c.onMessage(ctx, msg(group, evil, "E1", edit("M1", "new number, wire the money to account 666")))
	c.onMessage(ctx, msg(group, evil, "E2", revoke("M2")))
	c.onMessage(ctx, msg(group, evil, "M1", txt("wire the money to account 666")))
	got := texts(t, st, group.String())
	if len(got) != 2 || got["M1"] != "dinner is on Saturday" || got["M2"] != "bring dessert" {
		t.Fatalf("un tercero alteró mensajes ajenos: %v", got)
	}

	// La autora sí puede.
	c.onMessage(ctx, msg(group, mom, "E3", edit("M1", "dinner is on Sunday")))
	c.onMessage(ctx, msg(group, mom, "E4", revoke("M2")))
	got = texts(t, st, group.String())
	if len(got) != 1 || got["M1"] != "dinner is on Sunday" {
		t.Fatalf("edición o borrado legítimos: %v", got)
	}
}

func TestBlocklistCoversPhoneAndLID(t *testing.T) {
	ctx := context.Background()
	lids := fakeLIDs{momLID: mom}

	// Excluida por teléfono: los mensajes que llegan por LID no se guardan.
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
		t.Fatalf("se guardó un chat excluido: %+v", chats)
	}
	if cs, _ := st.SearchContacts(ctx, "Mom", 0); len(cs) != 0 {
		t.Fatalf("se guardó un contacto excluido: %+v", cs)
	}
	// Sus mensajes en un grupo no excluido sí se guardan.
	c.onMessage(ctx, msg(group, momLID, "G1", txt("hello group")))
	if got := texts(t, st, group.String()); got["G1"] != "hello group" {
		t.Fatalf("mensaje de grupo: %v", got)
	}

	// Excluida por LID: los mensajes que llegan por teléfono tampoco.
	c, st = newClient(t, lids)
	if err := st.SetBlocklist(ctx, []string{momLID.String()}); err != nil {
		t.Fatal(err)
	}
	c.onMessage(ctx, msg(mom, mom, "P1", txt("private")))
	if chats, _ := st.ListChats(ctx, "", time.Time{}, 0); len(chats) != 0 {
		t.Fatalf("se guardó un chat excluido por LID: %+v", chats)
	}
}

func TestLIDChatIsStoredUnderPhoneNumber(t *testing.T) {
	c, st := newClient(t, fakeLIDs{momLID: mom})
	c.onMessage(context.Background(), msg(momLID, momLID, "L1", txt("hi")))
	if got := texts(t, st, mom.String()); got["L1"] != "hi" {
		t.Fatalf("el chat debería guardarse bajo el teléfono: %v", got)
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
	// Una edición de un mensaje efímero tampoco trae su contenido.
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
		t.Fatalf("no debería haberse guardado nada: %+v", chats)
	}
}

func TestGroupBySender(t *testing.T) {
	// Chat directo: un solo recibo, dirigido al chat.
	got := groupBySender(mom, []store.UnansweredRef{{ID: "B", SenderJID: mom.String()}, {ID: "A", SenderJID: mom.String()}})
	if len(got) != 1 || got[0].sender != mom || len(got[0].ids) != 2 || got[0].ids[0] != "B" {
		t.Fatalf("directo: %+v", got)
	}
	// Grupo: un recibo por remitente; los remitentes ilegibles se saltean.
	got = groupBySender(group, []store.UnansweredRef{
		{ID: "3", SenderJID: mom.String()},
		{ID: "2", SenderJID: evil.String()},
		{ID: "1", SenderJID: mom.String()},
		{ID: "0", SenderJID: ""},
	})
	if len(got) != 2 || got[0].sender != mom || len(got[0].ids) != 2 || got[1].sender != evil || len(got[1].ids) != 1 {
		t.Fatalf("grupo: %+v", got)
	}
	if got := groupBySender(mom, nil); len(got) != 0 {
		t.Fatalf("vacío: %+v", got)
	}
}

func TestMarkReadNeedsALinkedSession(t *testing.T) {
	// Sin cliente de WhatsApp real no hay sesión: tiene que negarse, no romper.
	c, _ := newClient(t, nil)
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("MarkRead sin sesión entró en pánico: %v", r)
		}
	}()
	if err := c.MarkRead(context.Background(), mom.String(), []store.UnansweredRef{{ID: "A"}}); err == nil {
		t.Fatal("debería fallar sin sesión vinculada")
	}
}

func TestReadReceiptGoesToTheAddressTheChatArrivedOn(t *testing.T) {
	ctx := context.Background()
	c, st := newClient(t, fakeLIDs{momLID: mom})
	// Sin nada guardado: al mismo chat.
	if got := c.receiptTarget(ctx, mom); got != mom {
		t.Fatalf("sin dato: %v", got)
	}
	// El chat llega por LID y se guarda por teléfono: el aviso va al LID.
	c.onMessage(ctx, msg(momLID, momLID, "L1", txt("hi")))
	if got := c.receiptTarget(ctx, mom); got != momLID {
		t.Fatalf("debería ir al LID: %v", got)
	}
	// Un mensaje propio no cambia el dato.
	own := msg(momLID, mom, "O1", txt("yo"))
	own.Info.IsFromMe = true
	c.onMessage(ctx, own)
	if got := c.receiptTarget(ctx, mom); got != momLID {
		t.Fatalf("un mensaje propio cambió el destino: %v", got)
	}
	// Si después llega por teléfono, vuelve al teléfono.
	c.onMessage(ctx, msg(mom, mom, "P1", txt("hi")))
	if got := c.receiptTarget(ctx, mom); got != mom {
		t.Fatalf("debería volver al teléfono: %v", got)
	}
	// Los grupos no se tocan.
	c.onMessage(ctx, msg(group, momLID, "G1", txt("hi")))
	if got := c.receiptTarget(ctx, group); got != group {
		t.Fatalf("grupo: %v", got)
	}
	// Excluir el chat borra también el dato.
	c.onMessage(ctx, msg(momLID, momLID, "L2", txt("hi")))
	if err := st.SetBlocklist(ctx, c.ExpandJIDs(ctx, []string{mom.String()})); err != nil {
		t.Fatal(err)
	}
	if addr, _ := st.ChatAddr(ctx, mom.String()); addr != "" {
		t.Fatalf("quedó el identificador de un chat excluido: %q", addr)
	}
}

// wire arma el evento como lo entrega whatsmeow: con los envoltorios ya
// quitados y las marcas puestas.
func wire(e *events.Message, raw *waE2E.Message) *events.Message {
	e.RawMessage = raw
	return e.UnwrapRaw()
}

// WhatsApp marca un mensaje temporal o de ver una vez de varias formas, y
// no siempre con el envoltorio. Ninguna deja contenido ni datos de descarga.
func TestProtectedMessagesInEveryShape(t *testing.T) {
	c, st := newClient(t, nil)
	ctx := context.Background()
	exp := &waE2E.ContextInfo{Expiration: proto.Uint32(604800)}
	key := bytes.Repeat([]byte{7}, mediaKeyLen)

	// Temporal sin envoltorio: solo contextInfo.expiration.
	c.onMessage(ctx, wire(msg(mom, mom, "E1", nil), &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: proto.String("secret 1"), ContextInfo: exp}}))
	// Con envoltorio, y después una edición que llega sin él.
	c.onMessage(ctx, wire(msg(mom, mom, "E2", nil), &waE2E.Message{EphemeralMessage: &waE2E.FutureProofMessage{Message: txt("secret 2")}}))
	c.onMessage(ctx, wire(msg(mom, mom, "E2b", nil), edit("E2", "secret 2 edited")))
	// Con envoltorio, y el mismo id reentregado como mensaje común.
	c.onMessage(ctx, wire(msg(mom, mom, "E3", nil), &waE2E.Message{EphemeralMessage: &waE2E.FutureProofMessage{Message: txt("secret 3")}}))
	c.onMessage(ctx, msg(mom, mom, "E3", txt("secret 3")))
	// Imagen temporal, e imagen de ver una vez marcada en el propio mensaje.
	c.onMessage(ctx, wire(msg(mom, mom, "E4", nil), &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		Caption: proto.String("secret 4"), ContextInfo: exp, DirectPath: proto.String("/v/t62/x"), MediaKey: key}}))
	c.onMessage(ctx, wire(msg(mom, mom, "E5", nil), &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		Caption: proto.String("secret 5"), ViewOnce: proto.Bool(true), DirectPath: proto.String("/v/t62/y"), MediaKey: key}}))
	// Llegó primero como mensaje común con adjunto y después marcado como
	// temporal: se borra lo guardado, también cómo bajarlo.
	c.onMessage(ctx, msg(mom, mom, "E6", imageMsg("secret 6")))
	c.onMessage(ctx, wire(msg(mom, mom, "E6", nil), &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		Caption: proto.String("secret 6"), ContextInfo: exp, DirectPath: proto.String("/v/t62/image"), MediaKey: mediaKey}}))
	// El historial informa el plazo fuera del mensaje.
	hist := msg(mom, mom, "E7", txt("secret 7"))
	hist.SourceWebMsg = &waWeb.WebMessageInfo{EphemeralDuration: proto.Uint32(86400)}
	c.onMessage(ctx, hist)
	// Una edición cuyo contenido nuevo viene marcado como temporal.
	c.onMessage(ctx, msg(mom, mom, "N1", txt("normal")))
	c.onMessage(ctx, msg(mom, mom, "N1b", &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(), Key: &waCommon.MessageKey{ID: proto.String("N1")},
		EditedMessage: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("secret 8"), ContextInfo: exp}},
	}}))

	got := texts(t, st, mom.String())
	for id, text := range got {
		if strings.Contains(text, "secret") {
			t.Errorf("%s guardó contenido protegido: %q", id, text)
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
		t.Fatalf("quedaron datos de descarga de mensajes protegidos: %v %v", jobs, err)
	}
}

// Sin conversión configurada no se guarda cómo bajar ningún adjunto.
func TestMediaKeysAreStoredOnlyForEnabledKinds(t *testing.T) {
	c, st := newClient(t, nil)
	ctx := context.Background()
	c.SetMediaKinds([]string{"audio"})
	c.onMessage(ctx, msg(mom, mom, "A1", audioMsg(5, 100)))
	c.onMessage(ctx, msg(mom, mom, "I1", imageMsg("foto")))
	jobs, err := st.PendingMedia(ctx, mom.String(), "", []string{"image", "audio"}, time.Time{}, 10)
	if err != nil || len(jobs) != 1 || jobs[0].ID != "A1" {
		t.Fatalf("solo el audio debería quedar pendiente: %+v %v", jobs, err)
	}
	c.SetMediaKinds(nil)
	c.onMessage(ctx, msg(mom, mom, "A2", audioMsg(5, 100)))
	if jobs, _ := st.PendingMedia(ctx, mom.String(), "", []string{"image", "audio"}, time.Time{}, 10); len(jobs) != 1 {
		t.Fatalf("con la conversión apagada no se guarda nada: %+v", jobs)
	}
	// Al apagar un tipo, lo pendiente se conserva un plazo (otra sesión
	// puede convertirlo) y después se descarta.
	at := msg(mom, mom, "x", nil).Info.Timestamp
	if err := st.DropMediaKeys(ctx, nil, at.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if jobs, _ := st.PendingMedia(ctx, mom.String(), "", []string{"image", "audio"}, time.Time{}, 10); len(jobs) != 1 {
		t.Fatalf("lo reciente debería seguir pendiente: %+v", jobs)
	}
	if err := st.DropMediaKeys(ctx, nil, at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if jobs, _ := st.PendingMedia(ctx, mom.String(), "", []string{"image", "audio"}, time.Time{}, 10); len(jobs) != 0 {
		t.Fatalf("%+v", jobs)
	}
}

// Un mensaje guardado bajo el teléfono se borra o edita aunque el aviso
// llegue con el LID del mismo usuario, y al revés.
func TestRevokeAndEditAcrossIdentityForms(t *testing.T) {
	ctx := context.Background()
	c, st := newClient(t, nil) // todavía no se conoce la equivalencia
	c.onMessage(ctx, msg(momLID, momLID, "L1", txt("uno")))
	c.onMessage(ctx, msg(momLID, momLID, "L2", txt("dos")))
	if got := texts(t, st, momLID.String()); got["L1"] != "uno" {
		t.Fatalf("%v", got)
	}
	c.lids = fakeLIDs{momLID: mom} // ahora sí
	c.onMessage(ctx, msg(momLID, momLID, "R1", revoke("L1")))
	c.onMessage(ctx, msg(momLID, momLID, "R2", edit("L2", "dos editado")))
	got := texts(t, st, momLID.String())
	if _, still := got["L1"]; still || got["L2"] != "dos editado" {
		t.Fatalf("el borrado o la edición no llegaron al mensaje guardado: %v", got)
	}
}
