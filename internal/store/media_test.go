package store

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func audioRef() *MediaRef {
	return &MediaRef{Kind: "audio", DirectPath: "/v/t62/abc", MediaKey: []byte("0123456789abcdef0123456789abcdef"),
		FileSHA256: []byte("sha"), FileEncSHA256: []byte("enc"), FileLength: 1234, Mimetype: "audio/ogg; codecs=opus", Seconds: 7}
}

func TestMediaLifecycle(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	img := &MediaRef{Kind: "image", DirectPath: "/v/img", MediaKey: []byte("0123456789abcdef0123456789abcdef"), FileLength: 99}
	must(s.UpsertMessages(ctx, []Message{
		{ID: "v1", ChatJID: juan, SenderJID: juan, TS: t0, Text: "[voice note]", Kind: "audio", Media: audioRef()},
		{ID: "v2", ChatJID: juan, SenderJID: juan, TS: t0.Add(time.Minute), Text: "[voice note]", Kind: "audio", Media: audioRef()},
		{ID: "i1", ChatJID: juan, SenderJID: juan, TS: t0.Add(2 * time.Minute), Text: "[image] la torta", Kind: "image", Media: img},
		{ID: "t1", ChatJID: juan, SenderJID: juan, TS: t0.Add(3 * time.Minute), Text: "texto", Kind: "text"},
	}))

	// Sin tipos habilitados no hay trabajo.
	if j, err := s.NextMedia(ctx, nil, time.Time{}); err != nil || j != nil {
		t.Fatalf("%+v %v", j, err)
	}
	// Solo audio: el más reciente primero.
	j, err := s.NextMedia(ctx, []string{"audio"}, time.Time{})
	must(err)
	if j == nil || j.ID != "v2" || j.Kind != "audio" || j.DirectPath != "/v/t62/abc" || len(j.MediaKey) != 32 || j.FileLength != 1234 || j.Seconds != 7 {
		t.Fatalf("%+v", j)
	}
	// Con imágenes habilitadas, la imagen (más nueva) va primero.
	if j, _ := s.NextMedia(ctx, []string{"audio", "image"}, time.Time{}); j == nil || j.ID != "i1" {
		t.Fatalf("%+v", j)
	}
	// notBefore deja afuera lo viejo.
	if j, _ := s.NextMedia(ctx, []string{"audio"}, t0.Add(30*time.Second)); j == nil || j.ID != "v2" {
		t.Fatalf("%+v", j)
	}
	if j, _ := s.NextMedia(ctx, []string{"audio"}, t0.Add(time.Hour)); j != nil {
		t.Fatalf("%+v", j)
	}

	// Terminar: el texto se agrega al mensaje y queda buscable.
	must(s.FinishMedia(ctx, juan, "v2", "[transcribed locally]", "llego en diez minutos"))
	ms, _ := s.GetMessages(ctx, juan, time.Time{}, time.Time{}, 0)
	if ms[1].Text != "[voice note]\n[transcribed locally] llego en diez minutos" {
		t.Fatalf("texto: %q", ms[1].Text)
	}
	if hits, _ := s.SearchMessages(ctx, "llego", "", time.Time{}, 0); len(hits) != 1 || hits[0].ID != "v2" {
		t.Fatalf("la transcripción debería ser buscable: %+v", hits)
	}
	// Repetirlo no duplica el texto.
	must(s.FinishMedia(ctx, juan, "v2", "[transcribed locally]", "otra vez"))
	if ms, _ = s.GetMessages(ctx, juan, time.Time{}, time.Time{}, 0); strings.Contains(ms[1].Text, "otra vez") {
		t.Fatalf("se agregó dos veces: %q", ms[1].Text)
	}
	// Una resincronización del historial no pisa la transcripción.
	must(s.UpsertMessages(ctx, []Message{{ID: "v2", ChatJID: juan, SenderJID: juan, TS: t0.Add(time.Minute), Text: "[voice note]", Kind: "audio", Media: audioRef()}}))
	if ms, _ = s.GetMessages(ctx, juan, time.Time{}, time.Time{}, 0); !strings.Contains(ms[1].Text, "llego en diez minutos") {
		t.Fatalf("la resincronización pisó la transcripción: %q", ms[1].Text)
	}

	// Los datos de descarga se borran al terminar.
	var path string
	var key []byte
	must(s.db.QueryRow(`SELECT direct_path, media_key FROM media WHERE id = 'v2'`).Scan(&path, &key))
	if path != "" || key != nil {
		t.Fatalf("quedaron datos de descarga: %q %v", path, key)
	}

	// Fallos: reintenta hasta el máximo y recién ahí lo da por perdido.
	if final, err := s.FailMedia(ctx, juan, "v1", "download failed", 2); err != nil || final {
		t.Fatalf("primer fallo: %v %v", final, err)
	}
	if j, _ := s.NextMedia(ctx, []string{"audio"}, time.Time{}); j == nil || j.ID != "v1" || j.Attempts != 1 {
		t.Fatalf("debería reintentarse: %+v", j)
	}
	if final, err := s.FailMedia(ctx, juan, "v1", "download failed", 2); err != nil || !final {
		t.Fatalf("segundo fallo: %v %v", final, err)
	}
	if j, _ := s.NextMedia(ctx, []string{"audio"}, time.Time{}); j != nil {
		t.Fatalf("un adjunto fallido no vuelve a la cola: %+v", j)
	}

	must(s.SkipMedia(ctx, juan, "i1", "too large"))
	counts, err := s.MediaCounts(ctx)
	must(err)
	if counts[MediaDone] != 1 || counts[MediaFailed] != 1 || counts[MediaSkipped] != 1 || counts[MediaPending] != 0 {
		t.Fatalf("%v", counts)
	}
	var withKeys int
	must(s.db.QueryRow(`SELECT COUNT(*) FROM media WHERE media_key IS NOT NULL OR direct_path <> ''`).Scan(&withKeys))
	if withKeys != 0 {
		t.Fatalf("quedaron %d adjuntos con datos de descarga", withKeys)
	}
}

func TestMediaCannotBeAttachedToSomeoneElsesMessage(t *testing.T) {
	s := newStore(t)
	seed(t, s)
	ctx := context.Background()
	// ana repite el id de un mensaje de juan e intenta colgarle un audio.
	if err := s.UpsertMessages(ctx, []Message{{ID: "m1", ChatJID: juan, SenderJID: ana, TS: t0, Text: "[voice note]", Kind: "audio", Media: audioRef()}}); err != nil {
		t.Fatal(err)
	}
	if j, _ := s.NextMedia(ctx, []string{"audio"}, time.Time{}); j != nil {
		t.Fatalf("se encoló un adjunto sobre un mensaje ajeno: %+v", j)
	}
}

func TestMediaFollowsTheMessage(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	add := func(id, chat string) {
		t.Helper()
		if err := s.UpsertMessages(ctx, []Message{{ID: id, ChatJID: chat, SenderJID: chat, TS: t0, Text: "[voice note]", Kind: "audio", Media: audioRef()}}); err != nil {
			t.Fatal(err)
		}
	}
	add("v1", juan)
	add("v2", ana)

	// El remitente borra el mensaje: el adjunto pendiente se va con él.
	if err := s.DeleteMessage(ctx, juan, "v1", juan); err != nil {
		t.Fatal(err)
	}
	// El chat pasa a excluido: lo mismo.
	if err := s.SetBlocklist(ctx, []string{ana}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM media`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("quedaron %d adjuntos huérfanos (%v)", n, err)
	}
	// Y un chat excluido no encola nada nuevo.
	add("v3", ana)
	if j, _ := s.NextMedia(ctx, []string{"audio"}, time.Time{}); j != nil {
		t.Fatalf("%+v", j)
	}
}

func TestMediaKeysDoNotSurviveOnDisk(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, DSN(dir+"/m.db"))
	if err != nil {
		t.Fatal(err)
	}
	const secret = "ZZCLAVEDEMEDIAZZ0123456789abcdef"
	ref := audioRef()
	ref.MediaKey = []byte(secret)
	if err := s.UpsertMessages(ctx, []Message{{ID: "v1", ChatJID: juan, SenderJID: juan, TS: t0, Text: "[voice note]", Kind: "audio", Media: ref}}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishMedia(ctx, juan, "v1", "[transcribed locally]", "hola"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		raw, err := os.ReadFile(dir + "/" + e.Name())
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), secret) {
			t.Errorf("%s todavía contiene la clave del adjunto", e.Name())
		}
	}
}
