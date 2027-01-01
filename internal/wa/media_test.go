package wa

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"

	"github.com/obsidis/o-whatsapp-mcp/internal/store"
)

var mediaKey = []byte("0123456789abcdef0123456789abcdef")

func audioMsg(seconds uint32, length uint64) *waE2E.Message {
	return &waE2E.Message{AudioMessage: &waE2E.AudioMessage{
		PTT: proto.Bool(true), DirectPath: proto.String("/v/t62/audio"), MediaKey: mediaKey,
		FileSHA256: []byte("sha"), FileEncSHA256: []byte("enc"), FileLength: proto.Uint64(length),
		Mimetype: proto.String("audio/ogg; codecs=opus"), Seconds: proto.Uint32(seconds),
	}}
}

func imageMsg(caption string) *waE2E.Message {
	return &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		Caption: proto.String(caption), DirectPath: proto.String("/v/t62/image"), MediaKey: mediaKey,
		FileLength: proto.Uint64(2048), Mimetype: proto.String("image/jpeg"),
	}}
}

type fakeDownload struct {
	data  []byte
	err   error
	calls int
}

func (f *fakeDownload) get(context.Context, store.MediaRef) ([]byte, error) {
	f.calls++
	return f.data, f.err
}

func newWorker(t *testing.T, c *Client, d *fakeDownload, cfg MediaConfig) *mediaWorker {
	t.Helper()
	cfg.TmpDir = filepath.Join(t.TempDir(), "tmp")
	cfg = cfg.withDefaults()
	return &mediaWorker{st: c.st, cfg: cfg, download: d.get, log: newLogger(io.Discard, "t"),
		now: func() time.Time { return time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC) }}
}

// sh builds a test command: the script receives the file path in $0.
func sh(script string) []string { return []string{"sh", "-c", script} }

func tmpFiles(t *testing.T, w *mediaWorker) []string {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(w.cfg.TmpDir, "*"))
	return files
}

func TestVoiceNoteIsTranscribedLocally(t *testing.T) {
	c, st := newClient(t, nil)
	ctx := context.Background()
	c.onMessage(ctx, msg(mom, mom, "V1", audioMsg(8, 4000)))
	c.onMessage(ctx, msg(mom, mom, "T1", txt("hola")))

	d := &fakeDownload{data: []byte("OggS fake audio bytes")}
	// The command checks that it receives the file with the downloaded content.
	w := newWorker(t, c, d, MediaConfig{AudioCmd: sh(`grep -q OggS "$0" && echo "  llego en diez minutos  "`)})

	did, err := w.step(ctx)
	if err != nil || !did {
		t.Fatalf("%v %v", did, err)
	}
	got := texts(t, st, mom.String())
	if got["V1"] != "[voice note]\n[transcribed locally] llego en diez minutos" {
		t.Fatalf("%q", got["V1"])
	}
	// The audio is not left on disk.
	if files := tmpFiles(t, w); len(files) != 0 {
		t.Fatalf("temporary files were left behind: %v", files)
	}
	// Nothing else to do: it does not download again.
	if did, _ := w.step(ctx); did || d.calls != 1 {
		t.Fatalf("did=%v downloads=%d", did, d.calls)
	}
}

func TestImagesOnlyWhenEnabled(t *testing.T) {
	c, st := newClient(t, nil)
	ctx := context.Background()
	c.onMessage(ctx, msg(mom, mom, "I1", imageMsg("la torta")))

	d := &fakeDownload{data: []byte("jpeg")}
	// Only audio configured: the image is not even downloaded.
	w := newWorker(t, c, d, MediaConfig{AudioCmd: sh(`echo x`)})
	if did, _ := w.step(ctx); did || d.calls != 0 {
		t.Fatalf("should not download images: did=%v downloads=%d", did, d.calls)
	}
	// With the image command, it is; the original caption is kept.
	w = newWorker(t, c, d, MediaConfig{ImageCmd: sh(`case "$0" in *.jpg) echo "a chocolate cake";; esac`)})
	if did, err := w.step(ctx); err != nil || !did {
		t.Fatalf("%v %v", did, err)
	}
	if got := texts(t, st, mom.String())["I1"]; got != "[image] la torta\n[described locally] a chocolate cake" {
		t.Fatalf("%q", got)
	}
}

func TestMediaLimitsAndFailures(t *testing.T) {
	ctx := context.Background()
	status := func(st *store.Store) map[string]int {
		m, err := st.MediaCounts(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}

	t.Run("too long or too large: discarded without downloading", func(t *testing.T) {
		c, st := newClient(t, nil)
		c.onMessage(ctx, msg(mom, mom, "L1", audioMsg(3600, 4000)))
		c.onMessage(ctx, msg(mom, mom, "L2", audioMsg(5, 500<<20)))
		d := &fakeDownload{data: []byte("x")}
		w := newWorker(t, c, d, MediaConfig{AudioCmd: sh(`echo x`)})
		w.step(ctx)
		w.step(ctx)
		if d.calls != 0 || status(st)[store.MediaSkipped] != 2 {
			t.Fatalf("downloads=%d statuses=%v", d.calls, status(st))
		}
	})

	t.Run("the declared size lies: discarded on download", func(t *testing.T) {
		c, st := newClient(t, nil)
		c.onMessage(ctx, msg(mom, mom, "B1", audioMsg(5, 100)))
		d := &fakeDownload{data: make([]byte, 2000)}
		w := newWorker(t, c, d, MediaConfig{AudioCmd: sh(`echo x`), MaxBytes: 1000})
		w.step(ctx)
		if status(st)[store.MediaSkipped] != 1 || len(tmpFiles(t, w)) != 0 {
			t.Fatalf("%v", status(st))
		}
	})

	t.Run("no longer on WhatsApp", func(t *testing.T) {
		c, st := newClient(t, nil)
		c.onMessage(ctx, msg(mom, mom, "G1", audioMsg(5, 100)))
		w := newWorker(t, c, &fakeDownload{err: errMediaGone}, MediaConfig{AudioCmd: sh(`echo x`)})
		w.step(ctx)
		if status(st)[store.MediaSkipped] != 1 {
			t.Fatalf("%v", status(st))
		}
	})

	t.Run("no connection does not count as an attempt", func(t *testing.T) {
		c, st := newClient(t, nil)
		c.onMessage(ctx, msg(mom, mom, "N1", audioMsg(5, 100)))
		w := newWorker(t, c, &fakeDownload{err: errNotReady}, MediaConfig{AudioCmd: sh(`echo x`)})
		for i := 0; i < 5; i++ {
			if did, err := w.step(ctx); did || err != nil {
				t.Fatalf("%v %v", did, err)
			}
		}
		if status(st)[store.MediaPending] != 1 {
			t.Fatalf("%v", status(st))
		}
	})

	t.Run("the command fails: retries and gives up, without leaving the file", func(t *testing.T) {
		c, st := newClient(t, nil)
		c.onMessage(ctx, msg(mom, mom, "F1", audioMsg(5, 100)))
		w := newWorker(t, c, &fakeDownload{data: []byte("x")}, MediaConfig{AudioCmd: sh(`echo "texto parcial secreto"; exit 3`), MaxAttempts: 2})
		w.step(ctx)
		if status(st)[store.MediaPending] != 1 {
			t.Fatalf("after 1 failure it should stay pending: %v", status(st))
		}
		w.step(ctx)
		if status(st)[store.MediaFailed] != 1 || len(tmpFiles(t, w)) != 0 {
			t.Fatalf("%v %v", status(st), tmpFiles(t, w))
		}
		// The output of a failed command does not reach the message.
		if got := texts(t, st, mom.String())["F1"]; got != "[voice note]" {
			t.Fatalf("%q", got)
		}
	})

	t.Run("a timeout also kills what the command started", func(t *testing.T) {
		c, _ := newClient(t, nil)
		c.onMessage(ctx, msg(mom, mom, "S2", audioMsg(5, 100)))
		pidFile := filepath.Join(t.TempDir(), "pid")
		// Like a script that runs another program inside.
		script := `sleep 30 & echo $! > ` + pidFile + `; wait`
		w := newWorker(t, c, &fakeDownload{data: []byte("x")}, MediaConfig{AudioCmd: sh(script), Timeout: 300 * time.Millisecond, MaxAttempts: 1})
		w.step(ctx)
		raw, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for syscall.Kill(pid, 0) == nil {
			if time.Now().After(deadline) {
				syscall.Kill(pid, syscall.SIGKILL)
				t.Fatalf("child process %d kept running", pid)
			}
			time.Sleep(20 * time.Millisecond)
		}
	})

	t.Run("the command hangs: it is cut off by the timeout", func(t *testing.T) {
		c, st := newClient(t, nil)
		c.onMessage(ctx, msg(mom, mom, "S1", audioMsg(5, 100)))
		w := newWorker(t, c, &fakeDownload{data: []byte("x")}, MediaConfig{AudioCmd: sh(`sleep 30`), Timeout: 200 * time.Millisecond, MaxAttempts: 1})
		start := time.Now()
		w.step(ctx)
		if time.Since(start) > 10*time.Second || status(st)[store.MediaFailed] != 1 || len(tmpFiles(t, w)) != 0 {
			t.Fatalf("took %v, statuses %v", time.Since(start), status(st))
		}
	})

	t.Run("huge or empty output", func(t *testing.T) {
		c, st := newClient(t, nil)
		c.onMessage(ctx, msg(mom, mom, "H1", audioMsg(5, 100)))
		w := newWorker(t, c, &fakeDownload{data: []byte("x")}, MediaConfig{AudioCmd: sh(`yes palabra | head -c 5000000`)})
		w.step(ctx)
		if got := texts(t, st, mom.String())["H1"]; len(got) > maxTextBytes+200 || !strings.HasSuffix(got, truncatedMark) {
			t.Fatalf("text of %d bytes", len(got))
		}
		c.onMessage(ctx, msg(mom, mom, "E1", audioMsg(5, 100)))
		w = newWorker(t, c, &fakeDownload{data: []byte("x")}, MediaConfig{AudioCmd: sh(`true`)})
		w.step(ctx)
		if got := texts(t, st, mom.String())["E1"]; got != "[voice note]\n[transcribed locally] (nothing recognized)" {
			t.Fatalf("%q", got)
		}
	})
}

func TestMediaIsNotQueuedForProtectedMessages(t *testing.T) {
	ctx := context.Background()
	c, st := newClient(t, nil)
	if err := st.SetBlocklist(ctx, []string{evil.String()}); err != nil {
		t.Fatal(err)
	}
	vo := msg(mom, mom, "V1", audioMsg(5, 100))
	vo.IsViewOnce = true
	eph := msg(mom, mom, "D1", audioMsg(5, 100))
	eph.IsEphemeral = true
	c.onMessage(ctx, vo)
	c.onMessage(ctx, eph)
	c.onMessage(ctx, msg(evil, evil, "B1", audioMsg(5, 100))) // excluded chat
	// Invalid download data.
	bad := audioMsg(5, 100)
	bad.AudioMessage.MediaKey = []byte("corta")
	c.onMessage(ctx, msg(mom, mom, "K1", bad))
	long := audioMsg(5, 100)
	long.AudioMessage.DirectPath = proto.String("/" + strings.Repeat("a", maxDirectPath+1))
	c.onMessage(ctx, msg(mom, mom, "K2", long))

	d := &fakeDownload{data: []byte("x")}
	w := newWorker(t, c, d, MediaConfig{AudioCmd: sh(`echo x`), ImageCmd: sh(`echo x`)})
	if did, err := w.step(ctx); did || err != nil || d.calls != 0 {
		t.Fatalf("there should be nothing to download: did=%v err=%v downloads=%d", did, err, d.calls)
	}
}

func TestConvertRunsWithoutAShell(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tmp")
	// An argument with metacharacters reaches the program as is.
	out, err := convert(context.Background(), []string{"printf", "%s|%s", "$(id); rm -rf /"}, dir, ".ogg", []byte("x"), 5*time.Second)
	if err != nil || !strings.HasPrefix(out, "$(id); rm -rf /|"+dir+"/media-") || !strings.HasSuffix(out, ".ogg") {
		t.Fatalf("%q %v", out, err)
	}
	// The file is private while it exists and so is the folder.
	// find -perm is the same on Linux and macOS (stat is not).
	out, err = convert(context.Background(), sh(`
[ -n "$(find "$0" -perm 600)" ] && echo file-private
[ -n "$(find "$(dirname "$0")" -maxdepth 0 -perm 700)" ] && echo dir-private`), dir, ".jpg", []byte("x"), 5*time.Second)
	if err != nil || !strings.Contains(out, "file-private") || !strings.Contains(out, "dir-private") {
		t.Fatalf("%q %v", out, err)
	}
	if _, err := convert(context.Background(), nil, dir, ".ogg", nil, time.Second); err == nil {
		t.Fatal("should fail without a command")
	}
	if _, err := convert(context.Background(), []string{"/no/existe"}, dir, ".ogg", nil, time.Second); err == nil {
		t.Fatal("a nonexistent program should fail")
	}
	if files, _ := os.ReadDir(dir); len(files) != 0 {
		t.Fatalf("files were left behind: %v", files)
	}
}

func TestRunMediaStopsAndIsOffByDefault(t *testing.T) {
	c, _ := newClient(t, nil)
	// With no commands configured it does nothing.
	done := make(chan struct{})
	go func() { c.RunMedia(context.Background(), MediaConfig{}); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RunMedia without configuration should return right away")
	}
	// Configured, it ends when the context is cancelled.
	ctx, cancel := context.WithCancel(context.Background())
	done = make(chan struct{})
	go func() {
		c.RunMedia(ctx, MediaConfig{AudioCmd: sh(`echo x`), TmpDir: t.TempDir(), Idle: 50 * time.Millisecond})
		close(done)
	}()
	time.Sleep(150 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("RunMedia did not end on cancel")
	}
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatal("context")
	}
}

func TestDownloadIsCappedByRealSize(t *testing.T) {
	// The download file stops past the maximum, without writing extra.
	f, err := os.CreateTemp(t.TempDir(), "media-dl-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cf := newCappedFile(f, 10)
	if n, err := cf.Write([]byte("12345678")); err != nil || n != 8 {
		t.Fatalf("%d %v", n, err)
	}
	if _, err := cf.Write([]byte("123")); !errors.Is(err, errTooBig) {
		t.Fatalf("should stop: %v", err)
	}
	if fi, _ := f.Stat(); fi.Size() != 8 {
		t.Fatalf("wrote too much: %d", fi.Size())
	}
	// whatsmeow writes with io.Copy, which uses ReadFrom if the destination
	// has it: the limit holds the same through that path and through WriteAt.
	f2, err := os.CreateTemp(t.TempDir(), "media-dl-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()
	var dst io.Writer = newCappedFile(f2, 10)
	if _, ok := dst.(io.ReaderFrom); ok {
		t.Fatal("cappedFile cannot offer ReadFrom: it skips the limit")
	}
	if _, err := io.Copy(dst, bytes.NewReader(make([]byte, 1<<20))); !errors.Is(err, errTooBig) {
		t.Fatalf("io.Copy should stop: %v", err)
	}
	if _, err := dst.(*cappedFile).WriteAt([]byte("123"), 9); !errors.Is(err, errTooBig) {
		t.Fatalf("WriteAt should stop: %v", err)
	}
	if fi, _ := f2.Stat(); fi.Size() > 10 {
		t.Fatalf("%d bytes got through with a maximum of 10", fi.Size())
	}

	// An attachment that declares little and weighs a lot is discarded, not retried.
	ctx := context.Background()
	c, st := newClient(t, nil)
	c.onMessage(ctx, msg(mom, mom, "BIG", audioMsg(5, 100)))
	d := &fakeDownload{err: fmt.Errorf("download: %w", errTooBig)}
	w := newWorker(t, c, d, MediaConfig{AudioCmd: sh(`echo x`)})
	res, err := w.convertChat(ctx, mom.String(), "", time.Time{}, 1)
	if err != nil || len(res) != 1 || res[0].Converted || res[0].Outcome != OutcomeTooLarge {
		t.Fatalf("%+v %v", res, err)
	}
	if counts, _ := st.MediaCounts(ctx); counts[store.MediaSkipped] != 1 {
		t.Fatalf("%v", counts)
	}
	if res, _ = w.convertChat(ctx, mom.String(), "", time.Time{}, 1); len(res) != 0 || d.calls != 1 {
		t.Fatalf("it was downloaded again: %+v, downloads=%d", res, d.calls)
	}
}
