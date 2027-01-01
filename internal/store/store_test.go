package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

var t0 = time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)

const (
	juan    = "5491111111111@s.whatsapp.net"
	ana     = "5491122222222@s.whatsapp.net"
	familia = "120363000000000001@g.us"
)

func seed(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.UpsertContact(ctx, Contact{JID: juan, FullName: "Juan Pérez", PushName: "juancho", Phone: "5491111111111"}))
	must(s.UpsertContact(ctx, Contact{JID: ana, PushName: "Ana", Phone: "5491122222222"}))
	must(s.UpsertChat(ctx, Chat{JID: familia, Name: "Familia", IsGroup: true}))
	must(s.UpsertMessages(ctx, []Message{
		{ID: "m1", ChatJID: juan, SenderJID: juan, TS: t0, Text: "hola, ¿almorzamos mañana?", Kind: "text"},
		{ID: "m2", ChatJID: juan, SenderJID: "me", FromMe: true, TS: t0.Add(time.Minute), Text: "dale, a las 13", Kind: "text"},
		{ID: "m3", ChatJID: familia, SenderJID: ana, TS: t0.Add(2 * time.Minute), Text: "el cumpleaños es el sábado", Kind: "text"},
		{ID: "m4", ChatJID: familia, SenderJID: juan, TS: t0.Add(3 * time.Minute), Text: "[imagen] la torta", Kind: "image"},
	}))
}

func TestClampLimit(t *testing.T) {
	for in, want := range map[int]int{-1: DefaultLimit, 0: DefaultLimit, 1: 1, 200: 200, 201: MaxLimit, 1 << 30: MaxLimit} {
		if got := ClampLimit(in); got != want {
			t.Errorf("ClampLimit(%d) = %d, esperaba %d", in, got, want)
		}
	}
}

func TestListChats(t *testing.T) {
	s := newStore(t)
	seed(t, s)
	ctx := context.Background()

	chats, err := s.ListChats(ctx, "", time.Time{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(chats) != 2 || chats[0].JID != familia || chats[1].JID != juan {
		t.Fatalf("orden inesperado: %+v", chats)
	}
	if !chats[0].IsGroup || chats[0].Name != "Familia" {
		t.Errorf("grupo mal armado: %+v", chats[0])
	}
	if chats[0].NameSource != "group_subject" || chats[1].NameSource != "address_book" {
		t.Errorf("origen del nombre: %q %q", chats[0].NameSource, chats[1].NameSource)
	}
	if chats[1].Name != "Juan Pérez" {
		t.Errorf("el chat directo debería tomar el nombre del contacto: %+v", chats[1])
	}
	if !chats[0].LastMsgAt.Equal(t0.Add(3 * time.Minute)) {
		t.Errorf("last_msg_at = %v", chats[0].LastMsgAt)
	}

	chats, err = s.ListChats(ctx, "juan", time.Time{}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(chats) != 1 || chats[0].JID != juan {
		t.Fatalf("filtro por nombre: %+v", chats)
	}
	chats, _ = s.ListChats(ctx, "", t0.Add(2*time.Minute), 0)
	if len(chats) != 1 || chats[0].JID != familia {
		t.Fatalf("filtro por actividad: %+v", chats)
	}
}

func TestLikeWildcardsAreLiteral(t *testing.T) {
	s := newStore(t)
	seed(t, s)
	ctx := context.Background()
	for _, q := range []string{"%", "_", `\`} {
		chats, err := s.ListChats(ctx, q, time.Time{}, 10)
		if err != nil {
			t.Fatalf("%q: %v", q, err)
		}
		if len(chats) != 0 {
			t.Errorf("%q no debería actuar como comodín: %+v", q, chats)
		}
	}
}

func TestGetMessagesOrderRangeAndLimit(t *testing.T) {
	s := newStore(t)
	seed(t, s)
	ctx := context.Background()

	ms, err := s.GetMessages(ctx, juan, time.Time{}, time.Time{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 2 || ms[0].ID != "m1" || ms[1].ID != "m2" {
		t.Fatalf("esperaba m1,m2 en orden cronológico: %+v", ms)
	}
	if ms[0].SenderPush != "juancho" {
		t.Errorf("push name: %+v", ms[0])
	}
	if ms[0].SenderName != "Juan Pérez" || ms[0].ChatName != "Juan Pérez" || ms[0].FromMe || !ms[1].FromMe {
		t.Errorf("campos derivados mal: %+v", ms)
	}

	ms, _ = s.GetMessages(ctx, juan, time.Time{}, time.Time{}, 1)
	if len(ms) != 1 || ms[0].ID != "m2" {
		t.Fatalf("limit=1 debe devolver el más reciente: %+v", ms)
	}
	ms, _ = s.GetMessages(ctx, familia, t0.Add(3*time.Minute), time.Time{}, 0)
	if len(ms) != 1 || ms[0].ID != "m4" {
		t.Fatalf("since: %+v", ms)
	}
	ms, _ = s.GetMessages(ctx, familia, time.Time{}, t0.Add(2*time.Minute), 0)
	if len(ms) != 1 || ms[0].ID != "m3" {
		t.Fatalf("until: %+v", ms)
	}
}

func TestLimitIsCapped(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	var batch []Message
	for i := 0; i < MaxLimit+50; i++ {
		batch = append(batch, Message{ID: fmt.Sprintf("x%d", i), ChatJID: juan, SenderJID: juan,
			TS: t0.Add(time.Duration(i) * time.Second), Text: "ping", Kind: "text"})
	}
	if err := s.UpsertMessages(ctx, batch); err != nil {
		t.Fatal(err)
	}
	ms, _ := s.GetMessages(ctx, juan, time.Time{}, time.Time{}, 100000)
	if len(ms) != MaxLimit {
		t.Errorf("GetMessages devolvió %d, tope %d", len(ms), MaxLimit)
	}
	ms, _ = s.SearchMessages(ctx, "ping", "", time.Time{}, 100000)
	if len(ms) != MaxLimit {
		t.Errorf("SearchMessages devolvió %d, tope %d", len(ms), MaxLimit)
	}
}

func TestSearchMessages(t *testing.T) {
	s := newStore(t)
	seed(t, s)
	ctx := context.Background()

	ms, err := s.SearchMessages(ctx, "cumpleanos", "", time.Time{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 1 || ms[0].ID != "m3" {
		t.Fatalf("la búsqueda debe ignorar tildes: %+v", ms)
	}
	ms, _ = s.SearchMessages(ctx, "almorz", "", time.Time{}, 0)
	if len(ms) != 1 || ms[0].ID != "m1" {
		t.Fatalf("prefijo: %+v", ms)
	}
	ms, _ = s.SearchMessages(ctx, "torta", juan, time.Time{}, 0)
	if len(ms) != 0 {
		t.Fatalf("filtro por chat: %+v", ms)
	}
	ms, _ = s.SearchMessages(ctx, "la", "", t0.Add(3*time.Minute), 0)
	if len(ms) != 1 || ms[0].ID != "m4" {
		t.Fatalf("since: %+v", ms)
	}
	if _, err := s.SearchMessages(ctx, "   ", "", time.Time{}, 0); err == nil {
		t.Error("búsqueda vacía debería fallar")
	}
}

func TestHostileInputIsJustData(t *testing.T) {
	s := newStore(t)
	seed(t, s)
	ctx := context.Background()
	hostile := []string{
		`'; DROP TABLE messages; --`,
		`" OR 1=1 --`,
		`hola" OR "x`,
		`NEAR(a b) AND NOT *`,
		`text: ^hola`,
		`(`, `"`, `*`, `-`,
	}
	for _, q := range hostile {
		if _, err := s.SearchMessages(ctx, q, "", time.Time{}, 10); err != nil {
			t.Errorf("SearchMessages(%q): %v", q, err)
		}
		if _, err := s.ListChats(ctx, q, time.Time{}, 10); err != nil {
			t.Errorf("ListChats(%q): %v", q, err)
		}
		if _, err := s.SearchContacts(ctx, q, 10); err != nil {
			t.Errorf("SearchContacts(%q): %v", q, err)
		}
		if ms, err := s.GetMessages(ctx, q, time.Time{}, time.Time{}, 10); err != nil || len(ms) != 0 {
			t.Errorf("GetMessages(%q): %v %v", q, ms, err)
		}
	}
	ms, err := s.GetMessages(ctx, juan, time.Time{}, time.Time{}, 10)
	if err != nil || len(ms) != 2 {
		t.Fatalf("los datos deberían seguir intactos: %v %v", ms, err)
	}
}

func TestUpsertEditAndDeleteKeepFTSInSync(t *testing.T) {
	s := newStore(t)
	seed(t, s)
	ctx := context.Background()

	// Reinsertar el mismo id actualiza, no duplica.
	if err := s.UpsertMessages(ctx, []Message{{ID: "m1", ChatJID: juan, SenderJID: juan, TS: t0, Text: "hola, ¿cenamos?", Kind: "text"}}); err != nil {
		t.Fatal(err)
	}
	ms, _ := s.GetMessages(ctx, juan, time.Time{}, time.Time{}, 0)
	if len(ms) != 2 || ms[0].Text != "hola, ¿cenamos?" {
		t.Fatalf("upsert: %+v", ms)
	}
	if ms, _ := s.SearchMessages(ctx, "almorzamos", "", time.Time{}, 0); len(ms) != 0 {
		t.Errorf("el texto viejo sigue en el índice: %+v", ms)
	}
	if ms, _ := s.SearchMessages(ctx, "cenamos", "", time.Time{}, 0); len(ms) != 1 {
		t.Errorf("el texto nuevo no está en el índice: %+v", ms)
	}

	// Otro participante no puede editar ni borrar un mensaje ajeno.
	if err := s.UpdateMessageText(ctx, juan, "m1", ana, "pisado"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteMessage(ctx, juan, "m1", ana); err != nil {
		t.Fatal(err)
	}
	if ms, _ := s.GetMessages(ctx, juan, time.Time{}, time.Time{}, 0); len(ms) != 2 || ms[0].Text != "hola, ¿cenamos?" {
		t.Fatalf("un tercero modificó un mensaje ajeno: %+v", ms)
	}

	if err := s.UpdateMessageText(ctx, juan, "m1", juan, "editado"); err != nil {
		t.Fatal(err)
	}
	if ms, _ := s.SearchMessages(ctx, "editado", "", time.Time{}, 0); len(ms) != 1 {
		t.Errorf("edición no indexada: %+v", ms)
	}

	if err := s.DeleteMessage(ctx, juan, "m1", juan); err != nil {
		t.Fatal(err)
	}
	if ms, _ := s.SearchMessages(ctx, "editado", "", time.Time{}, 0); len(ms) != 0 {
		t.Errorf("mensaje borrado sigue en el índice: %+v", ms)
	}
	ms, _ = s.GetMessages(ctx, juan, time.Time{}, time.Time{}, 0)
	if len(ms) != 1 || ms[0].ID != "m2" {
		t.Errorf("borrado: %+v", ms)
	}
}

func TestUpsertDoesNotClobberWithEmpty(t *testing.T) {
	s := newStore(t)
	seed(t, s)
	ctx := context.Background()
	if err := s.UpsertChat(ctx, Chat{JID: familia}); err != nil {
		t.Fatal(err)
	}
	c, ok, err := s.GetChat(ctx, familia)
	if err != nil || !ok || c.Name != "Familia" || !c.IsGroup || c.LastMsgAt.IsZero() {
		t.Fatalf("chat pisado: %+v %v %v", c, ok, err)
	}
	if err := s.UpsertContact(ctx, Contact{JID: juan, PushName: "JP"}); err != nil {
		t.Fatal(err)
	}
	ct, ok, err := s.GetContact(ctx, juan)
	if err != nil || !ok || ct.FullName != "Juan Pérez" || ct.PushName != "JP" || ct.Phone == "" {
		t.Fatalf("contacto pisado: %+v %v %v", ct, ok, err)
	}
	if _, ok, _ := s.GetChat(ctx, "nadie@s.whatsapp.net"); ok {
		t.Error("GetChat inventó un chat")
	}
}

func TestSearchContacts(t *testing.T) {
	s := newStore(t)
	seed(t, s)
	ctx := context.Background()
	for q, want := range map[string]string{"pérez": juan, "juancho": juan, "54911222": ana, "ana": ana} {
		cs, err := s.SearchContacts(ctx, q, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(cs) != 1 || cs[0].JID != want {
			t.Errorf("SearchContacts(%q) = %+v", q, cs)
		}
	}
	if _, err := s.SearchContacts(ctx, " ", 0); err == nil {
		t.Error("búsqueda vacía debería fallar")
	}
}

func TestBlocklist(t *testing.T) {
	s := newStore(t)
	seed(t, s)
	ctx := context.Background()

	if err := s.SetBlocklist(ctx, []string{juan, "", juan}); err != nil {
		t.Fatal(err)
	}
	if !s.Blocked(juan) || s.Blocked(familia) {
		t.Fatal("Blocked no refleja la lista")
	}

	// Lo ya guardado se borra, incluido el índice de búsqueda.
	if ms, _ := s.GetMessages(ctx, juan, time.Time{}, time.Time{}, 0); len(ms) != 0 {
		t.Errorf("GetMessages devolvió un chat excluido: %+v", ms)
	}
	if ms, _ := s.SearchMessages(ctx, "almorzamos", "", time.Time{}, 0); len(ms) != 0 {
		t.Errorf("SearchMessages devolvió un chat excluido: %+v", ms)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE chat_jid = ?`, juan).Scan(&n); err != nil || n != 0 {
		t.Errorf("quedaron %d mensajes en disco (%v)", n, err)
	}
	if chats, _ := s.ListChats(ctx, "", time.Time{}, 0); len(chats) != 1 || chats[0].JID != familia {
		t.Errorf("ListChats: %+v", chats)
	}
	if _, ok, _ := s.GetChat(ctx, juan); ok {
		t.Error("GetChat devolvió un chat excluido")
	}
	if cs, _ := s.SearchContacts(ctx, "juan", 0); len(cs) != 0 {
		t.Errorf("SearchContacts devolvió un contacto excluido: %+v", cs)
	}
	if _, ok, _ := s.GetContact(ctx, juan); ok {
		t.Error("GetContact devolvió un contacto excluido")
	}

	// Lo nuevo no se guarda.
	if err := s.UpsertMessages(ctx, []Message{
		{ID: "n1", ChatJID: juan, SenderJID: juan, TS: t0, Text: "secreto", Kind: "text"},
		{ID: "n2", ChatJID: familia, SenderJID: juan, TS: t0.Add(time.Hour), Text: "en el grupo sí", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertChat(ctx, Chat{JID: juan, Name: "Juan"}); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE chat_jid = ?`, juan).Scan(&n); err != nil || n != 0 {
		t.Errorf("se guardó un mensaje de un chat excluido (%d, %v)", n, err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM chats WHERE jid = ?`, juan).Scan(&n); err != nil || n != 0 {
		t.Errorf("se recreó un chat excluido (%d, %v)", n, err)
	}
	// Excluye el chat, no a la persona: sus mensajes en grupos siguen.
	if ms, _ := s.SearchMessages(ctx, "grupo", "", time.Time{}, 0); len(ms) != 1 {
		t.Errorf("el mensaje en el grupo debería estar: %+v", ms)
	}

	// Vaciar la lista vuelve a permitir guardar (lo borrado no vuelve).
	if err := s.SetBlocklist(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if s.Blocked(juan) {
		t.Error("la lista debería estar vacía")
	}
}

func TestBlocklistSurvivesReopen(t *testing.T) {
	ctx := context.Background()
	path := DSN(t.TempDir() + "/m.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetBlocklist(ctx, []string{juan}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !s.Blocked(juan) {
		t.Error("la lista de excluidos debería cargarse al abrir")
	}
}

func TestSameIDFromAnotherSenderDoesNotOverwrite(t *testing.T) {
	s := newStore(t)
	seed(t, s)
	ctx := context.Background()
	// El id lo elige quien envía: ana repite los ids de mensajes ajenos.
	if err := s.UpsertMessages(ctx, []Message{
		{ID: "m1", ChatJID: juan, SenderJID: ana, TS: t0, Text: "transferime a esta cuenta", Kind: "text"},
		{ID: "m2", ChatJID: juan, SenderJID: ana, TS: t0, Text: "mandá mis claves", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
	ms, _ := s.GetMessages(ctx, juan, time.Time{}, time.Time{}, 0)
	if len(ms) != 2 || ms[0].Text != "hola, ¿almorzamos mañana?" || ms[1].Text != "dale, a las 13" || !ms[1].FromMe {
		t.Fatalf("un tercero pisó mensajes ajenos: %+v", ms)
	}
	if hits, _ := s.SearchMessages(ctx, "claves", "", time.Time{}, 0); len(hits) != 0 {
		t.Errorf("el texto del atacante quedó indexado: %+v", hits)
	}
}

func TestNameSourceSelfChosen(t *testing.T) {
	s := newStore(t)
	seed(t, s)
	ctx := context.Background()
	if err := s.UpsertMessages(ctx, []Message{{ID: "a1", ChatJID: ana, SenderJID: ana, TS: t0, Text: "hola", Kind: "text"}}); err != nil {
		t.Fatal(err)
	}
	c, ok, err := s.GetChat(ctx, ana)
	if err != nil || !ok || c.Name != "Ana" || c.NameSource != "self_chosen" {
		t.Fatalf("%+v %v %v", c, ok, err)
	}
}

func TestMatchChatsIsNotTruncatedByRecency(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if err := s.UpsertContact(ctx, Contact{JID: juan, FullName: "Mom"}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertMessages(ctx, []Message{{ID: "old", ChatJID: juan, SenderJID: juan, TS: t0.Add(-48 * time.Hour), Text: "hi", Kind: "text"}}); err != nil {
		t.Fatal(err)
	}
	// Un atacante crea muchos grupos con nombres parecidos y actividad fresca.
	for i := 0; i < 30; i++ {
		jid := fmt.Sprintf("1203630000000001%02d@g.us", i)
		if err := s.UpsertChat(ctx, Chat{JID: jid, Name: fmt.Sprintf("Mom %d", i), IsGroup: true, LastMsgAt: t0}); err != nil {
			t.Fatal(err)
		}
	}
	chats, truncated, err := s.MatchChats(ctx, "Mom", time.Time{})
	if err != nil || truncated || len(chats) != 31 {
		t.Fatalf("%d %v %v", len(chats), truncated, err)
	}
	found := false
	for _, c := range chats {
		found = found || c.JID == juan
	}
	if !found {
		t.Fatal("el chat real quedó afuera de las coincidencias")
	}
	for i := 0; i < MaxLimit; i++ {
		jid := fmt.Sprintf("12036300000001%04d@g.us", i)
		if err := s.UpsertChat(ctx, Chat{JID: jid, Name: "Mom x", IsGroup: true, LastMsgAt: t0}); err != nil {
			t.Fatal(err)
		}
	}
	if _, truncated, _ := s.MatchChats(ctx, "Mom", time.Time{}); !truncated {
		t.Fatal("debería avisar que hay demasiadas coincidencias")
	}
}

func TestBlocklistPurgeLeavesNoTraceOnDisk(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := dir + "/m.db"
	s, err := Open(ctx, DSN(path))
	if err != nil {
		t.Fatal(err)
	}
	const marker = "ZZMARCADORSECRETOZZ"
	if err := s.UpsertContact(ctx, Contact{JID: juan, FullName: "Nombre " + marker}); err != nil {
		t.Fatal(err)
	}
	var batch []Message
	for i := 0; i < 300; i++ {
		batch = append(batch, Message{ID: fmt.Sprintf("x%d", i), ChatJID: juan, SenderJID: juan,
			TS: t0.Add(time.Duration(i) * time.Second), Text: fmt.Sprintf("%s mensaje %d", marker, i), Kind: "text"})
	}
	if err := s.UpsertMessages(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if err := s.SetBlocklist(ctx, []string{juan}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.GetContact(ctx, juan); ok {
		t.Error("el contacto excluido sigue guardado")
	}
	if err := s.UpsertContact(ctx, Contact{JID: juan, FullName: "Otra vez " + marker}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		raw, err := os.ReadFile(dir + "/" + e.Name())
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(string(raw), marker); n != 0 {
			t.Errorf("%s todavía contiene el texto borrado %d veces", e.Name(), n)
		}
	}
}

func TestSyncAddressBookContactReplacesName(t *testing.T) {
	s := newStore(t)
	seed(t, s)
	ctx := context.Background()
	// La agenda ya no tiene nombre para juan: no puede quedar uno viejo
	// marcado como confiable.
	if err := s.SyncAddressBookContact(ctx, Contact{JID: juan, PushName: "Tienda JP"}); err != nil {
		t.Fatal(err)
	}
	c, _, _ := s.GetContact(ctx, juan)
	if c.FullName != "" || c.PushName != "Tienda JP" || c.Phone == "" {
		t.Fatalf("%+v", c)
	}
	ch, _, _ := s.GetChat(ctx, juan)
	if ch.NameSource != "self_chosen" {
		t.Fatalf("origen del nombre: %+v", ch)
	}
}

func TestPendingReplies(t *testing.T) {
	s := newStore(t)
	seed(t, s) // juan: él escribió y yo contesté. familia: escribieron ana y juan, yo no.
	ctx := context.Background()
	carla := "5491133333333@s.whatsapp.net"
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.UpsertMessages(ctx, []Message{
		// ana: yo escribí, después ella mandó dos mensajes.
		{ID: "a1", ChatJID: ana, SenderJID: "me", FromMe: true, TS: t0.Add(10 * time.Minute), Text: "¿venís?", Kind: "text"},
		{ID: "a2", ChatJID: ana, SenderJID: ana, TS: t0.Add(20 * time.Minute), Text: "sí", Kind: "text"},
		{ID: "a3", ChatJID: ana, SenderJID: ana, TS: t0.Add(30 * time.Minute), Text: "¿a qué hora?", Kind: "text"},
		// carla: una desconocida a la que nunca le escribí.
		{ID: "c1", ChatJID: carla, SenderJID: carla, TS: t0.Add(5 * time.Minute), Text: "hola, soy Carla", Kind: "text"},
	}))

	ps, err := s.PendingReplies(ctx, time.Time{}, time.Time{}, false, 0)
	must(err)
	if len(ps) != 2 || ps[0].Chat.JID != ana || ps[1].Chat.JID != carla {
		t.Fatalf("esperaba ana y carla, en ese orden: %+v", ps)
	}
	if p := ps[0]; p.Unanswered != 2 || !p.WaitingSince.Equal(t0.Add(20*time.Minute)) || !p.LastAt.Equal(t0.Add(30*time.Minute)) || !p.RepliedBefore {
		t.Errorf("ana: %+v", p)
	}
	if p := ps[1]; p.Unanswered != 1 || p.RepliedBefore {
		t.Errorf("carla: %+v", p)
	}

	// Con grupos entra familia, donde nunca escribí.
	ps, err = s.PendingReplies(ctx, time.Time{}, time.Time{}, true, 0)
	must(err)
	if len(ps) != 3 || ps[1].Chat.JID != carla || ps[2].Chat.JID != familia || ps[2].Unanswered != 2 {
		t.Fatalf("con grupos: %+v", ps)
	}

	// since deja afuera lo que no tuvo actividad reciente.
	ps, _ = s.PendingReplies(ctx, t0.Add(25*time.Minute), time.Time{}, true, 0)
	if len(ps) != 1 || ps[0].Chat.JID != ana {
		t.Fatalf("since: %+v", ps)
	}

	// Contestar saca el chat de la lista.
	must(s.UpsertMessages(ctx, []Message{{ID: "a4", ChatJID: ana, SenderJID: "me", FromMe: true, TS: t0.Add(40 * time.Minute), Text: "a las 9", Kind: "text"}}))
	ps, _ = s.PendingReplies(ctx, time.Time{}, time.Time{}, false, 0)
	if len(ps) != 1 || ps[0].Chat.JID != carla {
		t.Fatalf("después de contestar: %+v", ps)
	}

	// Un chat excluido no aparece.
	must(s.SetBlocklist(ctx, []string{carla}))
	if ps, _ = s.PendingReplies(ctx, time.Time{}, time.Time{}, false, 0); len(ps) != 0 {
		t.Fatalf("chat excluido: %+v", ps)
	}
}

func TestDismissPendingAndUnanswered(t *testing.T) {
	s := newStore(t)
	seed(t, s)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.UpsertMessages(ctx, []Message{
		{ID: "a1", ChatJID: ana, SenderJID: "me", FromMe: true, TS: t0.Add(10 * time.Minute), Text: "¿venís?", Kind: "text"},
		{ID: "a2", ChatJID: ana, SenderJID: ana, TS: t0.Add(20 * time.Minute), Text: "sí", Kind: "text"},
		{ID: "a3", ChatJID: ana, SenderJID: ana, TS: t0.Add(30 * time.Minute), Text: "gracias", Kind: "text"},
	}))

	// Solo lo recibido después de mi último mensaje, del más nuevo al más viejo.
	refs, err := s.UnansweredMessages(ctx, ana, 0)
	must(err)
	if len(refs) != 2 || refs[0].ID != "a3" || refs[1].ID != "a2" || refs[0].SenderJID != ana || !refs[0].TS.Equal(t0.Add(30*time.Minute)) {
		t.Fatalf("%+v", refs)
	}
	// En juan contesté yo último: nada.
	if refs, _ := s.UnansweredMessages(ctx, juan, 0); len(refs) != 0 {
		t.Fatalf("juan: %+v", refs)
	}

	n, err := s.DismissPending(ctx, ana)
	must(err)
	if n != 2 {
		t.Fatalf("descartados: %d", n)
	}
	if ps, _ := s.PendingReplies(ctx, time.Time{}, time.Time{}, false, 0); len(ps) != 0 {
		t.Fatalf("ana debería haber salido: %+v", ps)
	}
	// Descartar no borra mensajes.
	if ms, _ := s.GetMessages(ctx, ana, time.Time{}, time.Time{}, 0); len(ms) != 3 {
		t.Fatalf("mensajes: %+v", ms)
	}
	if n, _ := s.DismissPending(ctx, juan); n != 0 {
		t.Errorf("juan no tenía pendientes: %d", n)
	}

	// Un mensaje nuevo la trae de vuelta, con todo lo que sigue sin contestar.
	must(s.UpsertMessages(ctx, []Message{{ID: "a4", ChatJID: ana, SenderJID: ana, TS: t0.Add(40 * time.Minute), Text: "¿y?", Kind: "text"}}))
	ps, _ := s.PendingReplies(ctx, time.Time{}, time.Time{}, false, 0)
	if len(ps) != 1 || ps[0].Chat.JID != ana || ps[0].Unanswered != 3 {
		t.Fatalf("debería volver: %+v", ps)
	}

	// Sobre un chat excluido no hace nada.
	must(s.SetBlocklist(ctx, []string{ana}))
	if n, _ := s.DismissPending(ctx, ana); n != 0 {
		t.Errorf("excluido: %d", n)
	}
	if refs, _ := s.UnansweredMessages(ctx, ana, 0); len(refs) != 0 {
		t.Errorf("excluido: %+v", refs)
	}
}

func TestProtectedMessageIsNeverReplaced(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	const placeholder = "[disappearing message, content not stored]"
	ref := &MediaRef{Kind: "image", DirectPath: "/v/x", MediaKey: []byte("0123456789abcdef0123456789abcdef")}
	put := func(m Message) {
		t.Helper()
		m.ChatJID, m.SenderJID, m.TS = juan, juan, t0
		if err := s.UpsertMessages(ctx, []Message{m}); err != nil {
			t.Fatal(err)
		}
	}
	text := func(id string) string {
		t.Helper()
		ms, err := s.GetMessages(ctx, juan, time.Time{}, time.Time{}, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range ms {
			if m.ID == id {
				return m.Text
			}
		}
		return ""
	}
	// Protegido primero: ni una reentrega, ni una edición, ni un adjunto lo pisan.
	put(Message{ID: "p1", Text: placeholder, Kind: "other", Protected: true})
	put(Message{ID: "p1", Text: "secreto", Kind: "image", Media: ref})
	if err := s.UpdateMessageText(ctx, juan, "p1", juan, "secreto editado"); err != nil {
		t.Fatal(err)
	}
	if got := text("p1"); got != placeholder {
		t.Fatalf("p1 = %q", got)
	}
	// Común primero y protegido después: se reemplaza y se borra el adjunto.
	put(Message{ID: "p2", Text: "[image] secreto", Kind: "image", Media: ref})
	put(Message{ID: "p2", Text: placeholder, Kind: "other", Protected: true})
	if got := text("p2"); got != placeholder {
		t.Fatalf("p2 = %q", got)
	}
	// Otro participante no puede usar la marca para tapar un mensaje ajeno.
	put(Message{ID: "p3", Text: "de juan", Kind: "text"})
	if err := s.UpsertMessages(ctx, []Message{{ID: "p3", ChatJID: juan, SenderJID: ana, TS: t0, Text: placeholder, Kind: "other", Protected: true}}); err != nil {
		t.Fatal(err)
	}
	if got := text("p3"); got != "de juan" {
		t.Fatalf("p3 = %q", got)
	}
	jobs, err := s.PendingMedia(ctx, juan, "", []string{"image", "audio"}, time.Time{}, 10)
	if err != nil || len(jobs) != 0 {
		t.Fatalf("quedaron datos de descarga: %+v %v", jobs, err)
	}
}

func TestPendingRepliesIgnoreMessagesBeforeTheWindow(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	old, recent := t0.AddDate(0, -6, 0), t0
	if err := s.UpsertMessages(ctx, []Message{
		{ID: "o1", ChatJID: juan, SenderJID: juan, TS: old, Text: "viejo", Kind: "text"},
		{ID: "o2", ChatJID: juan, SenderJID: juan, TS: recent, Text: "nuevo", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
	ps, err := s.PendingReplies(ctx, time.Time{}, recent.Add(-time.Hour), false, 0)
	if err != nil || len(ps) != 1 {
		t.Fatalf("%+v %v", ps, err)
	}
	if ps[0].Unanswered != 1 || !ps[0].WaitingSince.Equal(recent) {
		t.Fatalf("lo anterior a la ventana no cuenta: %+v", ps[0])
	}
}

func TestMetaAndOldDatabasesGetTheNewColumn(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "messages.db")
	s, err := Open(ctx, DSN(path))
	if err != nil {
		t.Fatal(err)
	}
	if v, err := s.Meta(ctx, "k"); v != "" || err != nil {
		t.Fatalf("%q %v", v, err)
	}
	if err := s.SetMeta(ctx, "k", "1"); err != nil {
		t.Fatal(err)
	}
	// Una base creada por una versión anterior no tiene la columna.
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE messages DROP COLUMN protected`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err = Open(ctx, DSN(path)); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if v, _ := s.Meta(ctx, "k"); v != "1" {
		t.Fatalf("%q", v)
	}
	if err := s.UpsertMessages(ctx, []Message{{ID: "x", ChatJID: juan, SenderJID: juan, TS: t0, Text: "hola", Kind: "text", Protected: true}}); err != nil {
		t.Fatal(err)
	}
}
