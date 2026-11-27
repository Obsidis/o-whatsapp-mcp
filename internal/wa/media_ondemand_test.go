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

	// Nada se convierte hasta que se pide.
	if n := d.calls; n != 0 {
		t.Fatalf("descargas antes de pedir: %d", n)
	}

	// Por defecto, el más reciente del chat pedido y solo ese chat.
	res, err := w.convertChat(ctx, mom.String(), "", time.Time{}, 1)
	if err != nil || len(res) != 1 || res[0].MessageID != "A3" || !res[0].Converted || res[0].Kind != "audio" {
		t.Fatalf("%+v %v", res, err)
	}
	got := texts(t, st, mom.String())
	if got["A3"] != "[voice note]\n[transcribed locally] hola" || got["A2"] != "[voice note]" || got["A1"] != "[voice note]" {
		t.Fatalf("%v", got)
	}
	if texts(t, st, evil.String())["E1"] != "[voice note]" || d.calls != 1 {
		t.Fatalf("se tocó otro chat o se bajó de más: descargas=%d", d.calls)
	}

	// Uno puntual.
	res, _ = w.convertChat(ctx, mom.String(), "A1", time.Time{}, 5)
	if len(res) != 1 || res[0].MessageID != "A1" || !res[0].Converted {
		t.Fatalf("%+v", res)
	}
	// Ya convertido: no se repite.
	if res, _ = w.convertChat(ctx, mom.String(), "A1", time.Time{}, 5); len(res) != 0 {
		t.Fatalf("no debería repetirse: %+v", res)
	}
	// El resto, respetando la ventana de tiempo.
	if res, _ = w.convertChat(ctx, mom.String(), "", at(5), 5); len(res) != 0 {
		t.Fatalf("fuera de la ventana: %+v", res)
	}
	if res, _ = w.convertChat(ctx, mom.String(), "", time.Time{}, 5); len(res) != 1 || res[0].MessageID != "A2" {
		t.Fatalf("%+v", res)
	}

	// Sin conexión: se informa y no cuenta como intento.
	w = newWorker(t, c, &fakeDownload{err: errNotReady}, MediaConfig{AudioCmd: sh(`echo hola`)})
	res, err = w.convertChat(ctx, evil.String(), "", time.Time{}, 5)
	if err != nil || len(res) != 1 || res[0].Converted || res[0].Outcome != OutcomeOffline {
		t.Fatalf("%+v %v", res, err)
	}
	counts, _ := st.MediaCounts(ctx)
	if counts[store.MediaPending] != 1 || counts[store.MediaDone] != 3 {
		t.Fatalf("%v", counts)
	}

	// Sin comando configurado no hay conversor.
	if c.NewMediaConverter(MediaConfig{}) != nil {
		t.Fatal("sin comandos no debería haber conversor")
	}
	// Al crearlo se borran los restos de una corrida interrumpida.
	tmp := t.TempDir()
	left := filepath.Join(tmp, "media-dl-123")
	keep := filepath.Join(tmp, "otra-cosa")
	for _, f := range []string{left, keep} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if c.NewMediaConverter(MediaConfig{AudioCmd: sh(`echo x`), TmpDir: tmp}) == nil {
		t.Fatal("con un comando debería haber conversor")
	}
	if _, err := os.Stat(left); !os.IsNotExist(err) {
		t.Fatal("quedó un adjunto de una corrida anterior")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatal("borró un archivo que no era suyo")
	}
}
