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

	// With no kinds enabled there is no work.
	if j, err := s.NextMedia(ctx, nil, time.Time{}); err != nil || j != nil {
		t.Fatalf("%+v %v", j, err)
	}
	// Audio only: the most recent first.
	j, err := s.NextMedia(ctx, []string{"audio"}, time.Time{})
	must(err)
	if j == nil || j.ID != "v2" || j.Kind != "audio" || j.DirectPath != "/v/t62/abc" || len(j.MediaKey) != 32 || j.FileLength != 1234 || j.Seconds != 7 {
		t.Fatalf("%+v", j)
	}
	// With images enabled, the image (newer) goes first.
	if j, _ := s.NextMedia(ctx, []string{"audio", "image"}, time.Time{}); j == nil || j.ID != "i1" {
		t.Fatalf("%+v", j)
	}
	// notBefore leaves out old messages.
	if j, _ := s.NextMedia(ctx, []string{"audio"}, t0.Add(30*time.Second)); j == nil || j.ID != "v2" {
		t.Fatalf("%+v", j)
	}
	if j, _ := s.NextMedia(ctx, []string{"audio"}, t0.Add(time.Hour)); j != nil {
		t.Fatalf("%+v", j)
	}

	// Finish: the text is appended to the message and becomes searchable.
	must(s.FinishMedia(ctx, juan, "v2", "[transcribed locally]", "llego en diez minutos"))
	ms, _ := s.GetMessages(ctx, juan, time.Time{}, time.Time{}, 0)
	if ms[1].Text != "[voice note]\n[transcribed locally] llego en diez minutos" {
		t.Fatalf("text: %q", ms[1].Text)
	}
	if hits, _ := s.SearchMessages(ctx, "llego", "", time.Time{}, 0); len(hits) != 1 || hits[0].ID != "v2" {
		t.Fatalf("the transcription should be searchable: %+v", hits)
	}
	// Repeating it does not duplicate the text.
	must(s.FinishMedia(ctx, juan, "v2", "[transcribed locally]", "otra vez"))
	if ms, _ = s.GetMessages(ctx, juan, time.Time{}, time.Time{}, 0); strings.Contains(ms[1].Text, "otra vez") {
		t.Fatalf("it was appended twice: %q", ms[1].Text)
	}
	// A history resync does not overwrite the transcription.
	must(s.UpsertMessages(ctx, []Message{{ID: "v2", ChatJID: juan, SenderJID: juan, TS: t0.Add(time.Minute), Text: "[voice note]", Kind: "audio", Media: audioRef()}}))
	if ms, _ = s.GetMessages(ctx, juan, time.Time{}, time.Time{}, 0); !strings.Contains(ms[1].Text, "llego en diez minutos") {
		t.Fatalf("the resync overwrote the transcription: %q", ms[1].Text)
	}

	// The download data is deleted on finish.
	var path string
	var key []byte
	must(s.db.QueryRow(`SELECT direct_path, media_key FROM media WHERE id = 'v2'`).Scan(&path, &key))
	if path != "" || key != nil {
		t.Fatalf("download data was left: %q %v", path, key)
	}

	// Failures: it retries up to the maximum and only then gives up.
	if final, err := s.FailMedia(ctx, juan, "v1", "download failed", 2); err != nil || final {
		t.Fatalf("first failure: %v %v", final, err)
	}
	if j, _ := s.NextMedia(ctx, []string{"audio"}, time.Time{}); j == nil || j.ID != "v1" || j.Attempts != 1 {
		t.Fatalf("it should be retried: %+v", j)
	}
	if final, err := s.FailMedia(ctx, juan, "v1", "download failed", 2); err != nil || !final {
		t.Fatalf("second failure: %v %v", final, err)
	}
	if j, _ := s.NextMedia(ctx, []string{"audio"}, time.Time{}); j != nil {
		t.Fatalf("a failed attachment does not go back to the queue: %+v", j)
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
		t.Fatalf("%d attachments left with download data", withKeys)
	}
}

func TestMediaCannotBeAttachedToSomeoneElsesMessage(t *testing.T) {
	s := newStore(t)
	seed(t, s)
	ctx := context.Background()
	// ana reuses the id of one of juan's messages and tries to hang an audio on it.
	if err := s.UpsertMessages(ctx, []Message{{ID: "m1", ChatJID: juan, SenderJID: ana, TS: t0, Text: "[voice note]", Kind: "audio", Media: audioRef()}}); err != nil {
		t.Fatal(err)
	}
	if j, _ := s.NextMedia(ctx, []string{"audio"}, time.Time{}); j != nil {
		t.Fatalf("an attachment was queued on someone else's message: %+v", j)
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

	// The sender deletes the message: the pending attachment goes with it.
	if err := s.DeleteMessage(ctx, juan, "v1", juan); err != nil {
		t.Fatal(err)
	}
	// The chat becomes excluded: same thing.
	if err := s.SetBlocklist(ctx, []string{ana}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM media`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d orphan attachments left (%v)", n, err)
	}
	// And an excluded chat queues nothing new.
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
			t.Errorf("%s still contains the attachment key", e.Name())
		}
	}
}
