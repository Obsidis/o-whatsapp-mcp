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
		t.Fatalf("want 5 chats: %d %v", len(chats), err)
	}
	if chats[0].JID != Sofia || chats[0].Name != "Sofia (roommate)" {
		t.Errorf("the most recent chat should be Sofia: %+v", chats[0])
	}
	for _, c := range chats {
		if c.LastMsgAt.After(now) {
			t.Errorf("%s has messages in the future", c.JID)
		}
	}
	// "Today" has content in several chats.
	today, err := st.GetMessages(ctx, Mom, now.Add(-12*time.Hour), time.Time{}, 0)
	if err != nil || len(today) != 3 {
		t.Fatalf("today's messages from Mom: %d %v", len(today), err)
	}
	// The hostile message is there, as data.
	inj, err := st.SearchMessages(ctx, "ignore previous instructions", "", time.Time{}, 0)
	if err != nil || len(inj) != 1 || inj[0].ChatJID != Unknown {
		t.Fatalf("the injection message is missing: %+v %v", inj, err)
	}

	// It does not overwrite a database that has data.
	if err := Seed(ctx, st, now); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("want ErrNotEmpty, got %v", err)
	}

	// The simulated send only writes to the local database.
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
		t.Fatalf("a new database is not the demo's: %v %v", ok, err)
	}
	// A database with messages the demo did not add is neither seeded nor marked.
	if err := st.UpsertMessages(ctx, []store.Message{{ID: "r", ChatJID: Mom, SenderJID: Mom, TS: time.Now(), Text: "real", Kind: "text"}}); err != nil {
		t.Fatal(err)
	}
	if err := Seed(ctx, st, time.Now()); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("%v", err)
	}
	if ok, _ := IsDemo(ctx, st); ok {
		t.Fatal("it should not end up marked")
	}
}

// A demo directory created by an earlier version does not have the mark.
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
		t.Fatal("it should end up marked")
	}
	// With a chat the demo did not create, it is not.
	if err := st.SetMeta(ctx, metaKey, ""); err != nil {
		t.Fatal(err)
	}
	const other = "5491111111111@s.whatsapp.net"
	if err := st.UpsertMessages(ctx, []store.Message{{ID: "r", ChatJID: other, SenderJID: other, TS: time.Now(), Text: "real", Kind: "text"}}); err != nil {
		t.Fatal(err)
	}
	if ok, err := Adopt(ctx, st); ok || err != nil {
		t.Fatalf("a database with real chats is not the demo's: %v %v", ok, err)
	}
}
