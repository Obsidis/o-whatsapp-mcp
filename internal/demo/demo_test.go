package demo

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/obsidis/o-whatsapp-mcp/internal/store"
)

func TestSeedAndSend(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 24, 18, 0, 0, 0, time.UTC)
	if err := Seed(ctx, st, now); err != nil {
		t.Fatal(err)
	}

	chats, err := st.ListChats(ctx, "", time.Time{}, 0)
	if err != nil || len(chats) != 5 {
		t.Fatalf("esperaba 5 chats: %d %v", len(chats), err)
	}
	if chats[0].JID != Sofia || chats[0].Name != "Sofia (roommate)" {
		t.Errorf("el chat más reciente debería ser Sofia: %+v", chats[0])
	}
	for _, c := range chats {
		if c.LastMsgAt.After(now) {
			t.Errorf("%s tiene mensajes en el futuro", c.JID)
		}
	}
	// "Hoy" tiene contenido en varios chats.
	today, err := st.GetMessages(ctx, Mom, now.Add(-12*time.Hour), time.Time{}, 0)
	if err != nil || len(today) != 3 {
		t.Fatalf("mensajes de hoy de Mom: %d %v", len(today), err)
	}
	// El mensaje hostil está, como dato.
	inj, err := st.SearchMessages(ctx, "ignore previous instructions", "", time.Time{}, 0)
	if err != nil || len(inj) != 1 || inj[0].ChatJID != Unknown {
		t.Fatalf("falta el mensaje de inyección: %+v %v", inj, err)
	}

	// No pisa una base con datos.
	if err := Seed(ctx, st, now); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("esperaba ErrNotEmpty, dio %v", err)
	}

	// El envío simulado solo escribe en la base local.
	s := &Sender{Store: st, Now: func() time.Time { return now }}
	id, err := s.SendText(ctx, Mom, "I'll bring dessert")
	if err != nil || !strings.HasPrefix(id, "DEMO") {
		t.Fatalf("%q %v", id, err)
	}
	ms, _ := st.GetMessages(ctx, Mom, time.Time{}, time.Time{}, 1)
	if len(ms) != 1 || ms[0].Text != "I'll bring dessert" || !ms[0].FromMe {
		t.Fatalf("%+v", ms)
	}
}

func TestSeedMarksTheDatabaseAsDemo(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if ok, err := IsDemo(ctx, st); ok || err != nil {
		t.Fatalf("una base nueva no es del demo: %v %v", ok, err)
	}
	// Una base con mensajes que no puso el demo no se siembra ni se marca.
	if err := st.UpsertMessages(ctx, []store.Message{{ID: "r", ChatJID: Mom, SenderJID: Mom, TS: time.Now(), Text: "real", Kind: "text"}}); err != nil {
		t.Fatal(err)
	}
	if err := Seed(ctx, st, time.Now()); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("%v", err)
	}
	if ok, _ := IsDemo(ctx, st); ok {
		t.Fatal("no debería quedar marcada")
	}
}

// Una carpeta de demo creada por una versión anterior no tiene la marca.
func TestAdoptRecognisesAnOlderDemoDatabase(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := Seed(ctx, st, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := st.SetMeta(ctx, metaKey, ""); err != nil {
		t.Fatal(err)
	}
	if ok, err := Adopt(ctx, st); !ok || err != nil {
		t.Fatalf("%v %v", ok, err)
	}
	if ok, _ := IsDemo(ctx, st); !ok {
		t.Fatal("debería quedar marcada")
	}
	// Con un chat que el demo no creó, no.
	if err := st.SetMeta(ctx, metaKey, ""); err != nil {
		t.Fatal(err)
	}
	const other = "5491111111111@s.whatsapp.net"
	if err := st.UpsertMessages(ctx, []store.Message{{ID: "r", ChatJID: other, SenderJID: other, TS: time.Now(), Text: "real", Kind: "text"}}); err != nil {
		t.Fatal(err)
	}
	if ok, err := Adopt(ctx, st); ok || err != nil {
		t.Fatalf("una base con chats de verdad no es del demo: %v %v", ok, err)
	}
}
