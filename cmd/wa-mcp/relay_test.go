package main

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"flag"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/obsidis/o-whatsapp-mcp/internal/mcpserver"
	"github.com/obsidis/o-whatsapp-mcp/internal/store"
)

type fakeSession struct {
	mu     sync.Mutex
	sent   []string
	closed bool
}

func (f *fakeSession) SendText(_ context.Context, jid, text string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, jid+":"+text)
	return "ID1", nil
}
func (f *fakeSession) MarkRead(context.Context, string, []store.UnansweredRef) error { return nil }
func (f *fakeSession) ReadReceiptsHidden(context.Context) bool                       { return true }
func (f *fakeSession) Close() {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
}

func (f *fakeSession) state() (bool, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed, len(f.sent)
}

type fakeConv struct{}

func (fakeConv) ConvertChat(context.Context, string, string, time.Time, int) ([]store.MediaResult, error) {
	return []store.MediaResult{{MessageID: "A1", Converted: true}}, nil
}

// lockAcquire builds an acquire that uses the real lock on path.
func lockAcquire(path string, sess *fakeSession) acquireFunc {
	return func(context.Context) (*active, error) {
		lock, ok, err := tryLock(path)
		if err != nil || !ok {
			return nil, err
		}
		return &active{lock: lock, client: sess, conv: fakeConv{}}, nil
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 400; i++ {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("did not happen in time: %s", what)
}

func TestSecondInstanceTakesOverWhenTheFirstExits(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	path := filepath.Join(t.TempDir(), "wa-mcp.lock")
	s1, s2 := &fakeSession{}, &fakeSession{}

	first := &relay{}
	if err := first.start(ctx, lockAcquire(path, s1), time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := first.Ready(); err != nil {
		t.Fatalf("the first one should hold the connection: %v", err)
	}

	second := &relay{}
	defer second.Close()
	if err := second.start(ctx, lockAcquire(path, s2), 5*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	// While the first one lives, the second does not send, mark or
	// convert, and says why without telling anyone to link again.
	err := second.Ready()
	if !errors.Is(err, mcpserver.ErrNoSender) || !strings.Contains(err.Error(), "another Claude Code session") ||
		!strings.Contains(err.Error(), "do not run `wa-mcp login`") {
		t.Fatalf("reason: %v", err)
	}
	if _, err := second.SendText(ctx, "j", "hola"); !errors.Is(err, mcpserver.ErrNoSender) {
		t.Fatalf("SendText without a connection: %v", err)
	}
	if err := second.MarkRead(ctx, "j", nil); !errors.Is(err, mcpserver.ErrNoSender) {
		t.Fatalf("MarkRead without a connection: %v", err)
	}
	if _, err := second.ConvertChat(ctx, "j", "", time.Time{}, 1); !errors.Is(err, mcpserver.ErrNoSender) {
		t.Fatalf("ConvertChat without a connection: %v", err)
	}
	if second.ReadReceiptsHidden(ctx) {
		t.Fatal("without a connection it should claim nothing about read receipts")
	}
	time.Sleep(30 * time.Millisecond)
	if second.Ready() == nil || len(s2.sent) != 0 {
		t.Fatal("the second one took the connection while the first was alive")
	}

	// The first one exits: the second takes it by itself.
	first.Close()
	if !s1.closed {
		t.Fatal("the first one did not close its client")
	}
	waitFor(t, "handover", func() bool { return second.Ready() == nil })
	if id, err := second.SendText(ctx, "j", "hola"); err != nil || id != "ID1" || len(s2.sent) != 1 {
		t.Fatalf("send after the handover: %q %v", id, err)
	}
	if res, err := second.ConvertChat(ctx, "j", "", time.Time{}, 1); err != nil || len(res) != 1 {
		t.Fatalf("conversion after the handover: %v %v", res, err)
	}
	if !second.ReadReceiptsHidden(ctx) {
		t.Fatal("after the handover it should ask the client")
	}

	// A third one does not take it away.
	third := &relay{}
	defer third.Close()
	if err := third.start(ctx, lockAcquire(path, &fakeSession{}), time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if third.Ready() == nil || second.Ready() != nil {
		t.Fatal("two instances with the connection at once")
	}
}

func TestRelayStartErrorsAndStates(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// An error on the first attempt is fatal.
	boom := errors.New("boom")
	r := &relay{}
	if err := r.start(ctx, func(context.Context) (*active, error) { return nil, boom }, time.Millisecond); !errors.Is(err, boom) {
		t.Fatalf("%v", err)
	}

	// With the lock but no linked account: it explains that, not the other reason.
	r = &relay{}
	sess := &fakeSession{}
	if err := r.start(ctx, func(context.Context) (*active, error) {
		return &active{client: sess, notReady: reasonNotLinked}, nil
	}, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := r.Ready(); err == nil || !strings.Contains(err.Error(), "no WhatsApp account is linked") {
		t.Fatalf("%v", err)
	}
	if _, err := r.SendText(ctx, "j", "x"); err == nil || len(sess.sent) != 0 {
		t.Fatal("sent without a linked account")
	}
	r.Close()
	if !sess.closed {
		t.Fatal("Close did not close the client")
	}

	// No converter configured.
	r = &relay{}
	r.set(&active{client: &fakeSession{}})
	if _, err := r.ConvertChat(ctx, "j", "", time.Time{}, 1); err == nil || errors.Is(err, mcpserver.ErrNoSender) {
		t.Fatalf("%v", err)
	}

	// An error on a retry does not stop the handover; on cancel, it stops trying.
	var mu sync.Mutex
	calls := 0
	r = &relay{}
	ctx2, cancel2 := context.WithCancel(ctx)
	if err := r.start(ctx2, func(context.Context) (*active, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		switch {
		case calls == 1:
			return nil, nil
		case calls < 4:
			return nil, boom
		}
		return &active{client: &fakeSession{}}, nil
	}, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "handover after errors", func() bool { return r.Ready() == nil })
	cancel2()
	r.Close()
}

func TestTakeOverMovesTheConnectionAndTellsTheOldSession(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	path := filepath.Join(t.TempDir(), "wa-mcp.lock")
	s1, s2 := &fakeSession{}, &fakeSession{}

	// The long interval of the first one shows that it does not take it
	// straight back from the second.
	first := &relay{}
	defer first.Close()
	if err := first.start(ctx, lockAcquire(path, s1), time.Hour); err != nil {
		t.Fatal(err)
	}
	second := &relay{
		holderName: func() string { return `"tarea-uno" (pid 1)` },
		// There are no signals in tests: it is released directly.
		askRelease: func() (string, error) {
			go first.release("tarea-dos")
			return `"tarea-uno" (pid 1)`, nil
		},
	}
	defer second.Close()
	if err := second.start(ctx, lockAcquire(path, s2), time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := second.Ready(); err == nil || !strings.Contains(err.Error(), "tarea-uno") ||
		!strings.Contains(err.Error(), "take_over") {
		t.Fatalf("should name whoever holds it and offer take_over: %v", err)
	}

	msg, err := second.TakeOver(ctx)
	if err != nil || !strings.Contains(msg, "tarea-uno") {
		t.Fatalf("take_over: %q %v", msg, err)
	}
	if closed, _ := s1.state(); second.Ready() != nil || !closed {
		t.Fatal("the connection did not move to the second one")
	}
	if _, err := second.SendText(ctx, "j", "hola"); err != nil {
		t.Fatalf("send after take_over: %v", err)
	}
	// The first one no longer sends and says who took it.
	_, err = first.SendText(ctx, "j", "hola")
	if !errors.Is(err, mcpserver.ErrNoSender) || !strings.Contains(err.Error(), `"tarea-dos" took over`) {
		t.Fatalf("the old session: %v", err)
	}

	// With the connection, take_over does nothing.
	if msg, err := second.TakeOver(ctx); err != nil || !strings.Contains(msg, "already holds") {
		t.Fatalf("%q %v", msg, err)
	}
}

func TestTakeOverErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	path := filepath.Join(t.TempDir(), "wa-mcp.lock")
	first := &relay{}
	defer first.Close()
	if err := first.start(ctx, lockAcquire(path, &fakeSession{}), time.Hour); err != nil {
		t.Fatal(err)
	}

	// No active handover configured.
	r := &relay{}
	defer r.Close()
	if err := r.start(ctx, lockAcquire(path, &fakeSession{}), time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := r.TakeOver(ctx); err == nil {
		t.Fatal("without askRelease it should fail")
	}
	// The other one does not release: it gives up in time and says so.
	old := takeOverWait
	takeOverWait = 30 * time.Millisecond
	defer func() { takeOverWait = old }()
	r.askRelease = func() (string, error) { return "terca", nil }
	if _, err := r.TakeOver(ctx); err == nil || !strings.Contains(err.Error(), "terca did not release") {
		t.Fatalf("%v", err)
	}
	// Old version that cannot release.
	r.askRelease = func() (string, error) { return "", errOldHolder }
	if _, err := r.TakeOver(ctx); !errors.Is(err, errOldHolder) {
		t.Fatalf("%v", err)
	}
}

func TestHolderFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "wa-mcp.lock")
	f, ok, err := tryLock(path)
	if err != nil || !ok {
		t.Fatal(err)
	}
	defer f.Close()
	if h, err := readHolder(path); err != nil || h.PID != 0 {
		t.Fatalf("empty: %+v %v", h, err)
	}
	// An old version leaves the file empty: nothing is sent to it.
	if _, err := askRelease(path, "yo"); !errors.Is(err, errOldHolder) {
		t.Fatalf("%v", err)
	}
	if err := writeHolder(f, holder{PID: 4242, Session: "tarea\nrara"}); err != nil {
		t.Fatal(err)
	}
	if err := writeHolder(f, holder{PID: 77, Session: "tarea-x"}); err != nil {
		t.Fatal(err)
	}
	h, err := readHolder(path)
	if err != nil || h.PID != 77 || h.Session != "tarea-x" || h.String() != `"tarea-x" (pid 77)` {
		t.Fatalf("%+v %v", h, err)
	}
	// A PID that is not wa-mcp gets no signals.
	if isWaMCP(os.Getpid()) || isWaMCP(0) {
		t.Fatal("isWaMCP accepted a process that is not wa-mcp")
	}
	if _, err := askRelease(path, "yo"); err == nil || !strings.Contains(err.Error(), "not a running wa-mcp") {
		t.Fatalf("%v", err)
	}
	// The handover request is read once and deleted.
	os.WriteFile(requestPath(path), []byte("tarea-y\n"), 0o600)
	if by := takeRequest(path); by != "tarea-y" {
		t.Fatal(by)
	}
	if by := takeRequest(path); by != "another session" {
		t.Fatal(by)
	}
}

// TestHelperProcess is not a test: it is the process that plays the
// other instance in TestAskReleaseSignalsARealProcess.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("WA_MCP_HELPER") != "1" {
		t.Skip("only runs as a helper process")
	}
	usr1 := make(chan os.Signal, 1)
	signal.Notify(usr1, syscall.SIGUSR1)
	os.Stdout.WriteString("ready\n")
	select {
	case <-usr1:
		os.Exit(0)
	case <-time.After(20 * time.Second):
		os.Exit(3)
	}
}

// With a real process named wa-mcp: it is recognized and the signal
// reaches it. Runs the same on Linux and on macOS, which has no /proc.
func TestAskReleaseSignalsARealProcess(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	exe := filepath.Join(dir, "wa-mcp")
	if err := os.WriteFile(exe, bin, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestHelperProcess$")
	cmd.Env = append(os.Environ(), "WA_MCP_HELPER=1")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("the helper process did not start: %q %v", line, err)
	}
	pid := cmd.Process.Pid
	if !isWaMCP(pid) {
		name, err := processName(pid)
		t.Fatalf("did not recognize wa-mcp: %q %v", name, err)
	}

	path := filepath.Join(dir, "wa-mcp.lock")
	f, ok, err := tryLock(path)
	if err != nil || !ok {
		t.Fatal(err)
	}
	defer f.Close()
	if err := writeHolder(f, holder{PID: pid, Session: "tarea-uno"}); err != nil {
		t.Fatal(err)
	}
	if h, err := askRelease(path, "tarea-dos"); err != nil || h.PID != pid {
		t.Fatalf("%+v %v", h, err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the signal did not arrive: %v", err)
	}
	if by := takeRequest(path); by != "tarea-dos" {
		t.Fatal(by)
	}
	if isWaMCP(pid) {
		t.Fatal("recognized a process that already exited")
	}
}

func TestSessionLinked(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "session.db")
	if ok, err := sessionLinked(path); ok || err != nil {
		t.Fatalf("no file: %v %v", ok, err)
	}
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE other (x)"); err != nil {
		t.Fatal(err)
	}
	if ok, err := sessionLinked(path); ok || err != nil {
		t.Fatalf("no table: %v %v", ok, err)
	}
	// Unlinked: the table exists, empty, and the file has data.
	if _, err := db.Exec("CREATE TABLE whatsmeow_device (jid TEXT)"); err != nil {
		t.Fatal(err)
	}
	if ok, err := sessionLinked(path); ok || err != nil {
		t.Fatalf("unlinked: %v %v", ok, err)
	}
	if _, err := db.Exec("INSERT INTO whatsmeow_device VALUES ('1@s.whatsapp.net')"); err != nil {
		t.Fatal(err)
	}
	if ok, err := sessionLinked(path); !ok || err != nil {
		t.Fatalf("linked: %v %v", ok, err)
	}
}

// A stray argument stops option parsing: what comes after it
// (for example --read-only) would be lost without warning.
func TestStrayArgumentIsRejected(t *testing.T) {
	parse := func(args ...string) (bool, error) {
		fs := flag.NewFlagSet("serve", flag.ContinueOnError)
		fs.String("transcribe-cmd", "", "")
		ro := fs.Bool("read-only", false, "")
		err := parseFlags(fs, args)
		return *ro, err
	}
	if ro, err := parse("--transcribe-cmd", "/x/t.sh", "--read-only"); err != nil || !ro {
		t.Fatalf("%v %v", ro, err)
	}
	if _, err := parse("--transcribe-cmd", "/x/t.sh", "es", "--read-only"); err == nil || !strings.Contains(err.Error(), `"es"`) {
		t.Fatalf("should reject the stray argument: %v", err)
	}
}

func TestHolderIsClearedOnRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wa-mcp.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeHolder(f, holder{PID: 4242, Session: "una sesión con nombre largo"}); err != nil {
		t.Fatal(err)
	}
	// A shorter one leaves nothing behind from the previous one.
	if err := writeHolder(f, holder{PID: 7, Session: "x"}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != "pid=7\nsession=x\n" {
		t.Fatalf("%q", b)
	}
	if err := releaseLock(f); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); len(b) != 0 {
		t.Fatalf("after releasing the lock nobody should be left to ask for the connection: %q", b)
	}
}
