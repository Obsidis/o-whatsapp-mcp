package wa

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"

	"github.com/obsidis/o-whatsapp-mcp/internal/store"
)

func TestConvertChatOnDemand(t *testing.T) {
	ctx := context.Background()
	c, st := newClient(t, nil)
	at := func(min int) time.Time { return time.Date(2026, 11, 24, 10, min, 0, 0, time.UTC) }
	add := func(chat types.JID, id string, min int) {
		t.Helper()
		m := msg(chat, chat, id, audioMsg(5, 100))
		m.Info.Timestamp = at(min)
		c.onMessage(ctx, m)
	}
	add(mom, "A1", 1)
	add(mom, "A2", 2)
	add(mom, "A3", 3)
	add(evil, "E1", 4)

	d := &fakeDownload{data: []byte("x")}
	w := newWorker(t, c, d, MediaConfig{AudioCmd: sh(`echo hola`)})

	// Nothing is converted until it is asked for.
	if n := d.calls; n != 0 {
		t.Fatalf("downloads before asking: %d", n)
	}

	// By default, the most recent of the requested chat and only that chat.
	res, err := w.convertChat(ctx, mom.String(), "", time.Time{}, 1)
	if err != nil || len(res) != 1 || res[0].MessageID != "A3" || !res[0].Converted || res[0].Kind != "audio" {
		t.Fatalf("%+v %v", res, err)
	}
	got := texts(t, st, mom.String())
	if got["A3"] != "[voice note]\n[transcribed locally] hola" || got["A2"] != "[voice note]" || got["A1"] != "[voice note]" {
		t.Fatalf("%v", got)
	}
	if texts(t, st, evil.String())["E1"] != "[voice note]" || d.calls != 1 {
		t.Fatalf("another chat was touched or too much was downloaded: downloads=%d", d.calls)
	}

	// A specific one.
	res, _ = w.convertChat(ctx, mom.String(), "A1", time.Time{}, 5)
	if len(res) != 1 || res[0].MessageID != "A1" || !res[0].Converted {
		t.Fatalf("%+v", res)
	}
	// Already converted: it is not repeated.
	if res, _ = w.convertChat(ctx, mom.String(), "A1", time.Time{}, 5); len(res) != 0 {
		t.Fatalf("should not be repeated: %+v", res)
	}
	// The rest, respecting the time window.
	if res, _ = w.convertChat(ctx, mom.String(), "", at(5), 5); len(res) != 0 {
		t.Fatalf("outside the window: %+v", res)
	}
	if res, _ = w.convertChat(ctx, mom.String(), "", time.Time{}, 5); len(res) != 1 || res[0].MessageID != "A2" {
		t.Fatalf("%+v", res)
	}

	// No connection: it is reported and does not count as an attempt.
	w = newWorker(t, c, &fakeDownload{err: errNotReady}, MediaConfig{AudioCmd: sh(`echo hola`)})
	res, err = w.convertChat(ctx, evil.String(), "", time.Time{}, 5)
	if err != nil || len(res) != 1 || res[0].Converted || res[0].Outcome != OutcomeOffline {
		t.Fatalf("%+v %v", res, err)
	}
	counts, _ := st.MediaCounts(ctx)
	if counts[store.MediaPending] != 1 || counts[store.MediaDone] != 3 {
		t.Fatalf("%v", counts)
	}

	// With no command configured there is no converter.
	if c.NewMediaConverter(MediaConfig{}) != nil {
		t.Fatal("with no commands there should be no converter")
	}
	// Creating it deletes the leftovers of an interrupted run.
	tmp := t.TempDir()
	left := filepath.Join(tmp, "media-dl-123")
	keep := filepath.Join(tmp, "otra-cosa")
	for _, f := range []string{left, keep} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if c.NewMediaConverter(MediaConfig{AudioCmd: sh(`echo x`), TmpDir: tmp}) == nil {
		t.Fatal("with a command there should be a converter")
	}
	if _, err := os.Stat(left); !os.IsNotExist(err) {
		t.Fatal("an attachment from an earlier run was left behind")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatal("deleted a file that was not its own")
	}
}
