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

// lockAcquire arma un acquire que usa el lock real sobre path.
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
	t.Fatalf("no pasó a tiempo: %s", what)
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
		t.Fatalf("la primera debería tener la conexión: %v", err)
	}

	second := &relay{}
	defer second.Close()
	if err := second.start(ctx, lockAcquire(path, s2), 5*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	// Mientras la primera vive, la segunda no envía, no marca y no
	// convierte, y dice por qué sin mandar a vincular de nuevo.
	err := second.Ready()
	if !errors.Is(err, mcpserver.ErrNoSender) || !strings.Contains(err.Error(), "another Claude Code session") ||
		!strings.Contains(err.Error(), "do not run `wa-mcp login`") {
		t.Fatalf("motivo: %v", err)
	}
	if _, err := second.SendText(ctx, "j", "hola"); !errors.Is(err, mcpserver.ErrNoSender) {
		t.Fatalf("SendText sin conexión: %v", err)
	}
	if err := second.MarkRead(ctx, "j", nil); !errors.Is(err, mcpserver.ErrNoSender) {
		t.Fatalf("MarkRead sin conexión: %v", err)
	}
	if _, err := second.ConvertChat(ctx, "j", "", time.Time{}, 1); !errors.Is(err, mcpserver.ErrNoSender) {
		t.Fatalf("ConvertChat sin conexión: %v", err)
	}
	if second.ReadReceiptsHidden(ctx) {
		t.Fatal("sin conexión no debería afirmar nada sobre las confirmaciones")
	}
	time.Sleep(30 * time.Millisecond)
	if second.Ready() == nil || len(s2.sent) != 0 {
		t.Fatal("la segunda tomó la conexión con la primera viva")
	}

	// La primera termina: la segunda la toma sola.
	first.Close()
	if !s1.closed {
		t.Fatal("la primera no cerró su cliente")
	}
	waitFor(t, "relevo", func() bool { return second.Ready() == nil })
	if id, err := second.SendText(ctx, "j", "hola"); err != nil || id != "ID1" || len(s2.sent) != 1 {
		t.Fatalf("envío después del relevo: %q %v", id, err)
	}
	if res, err := second.ConvertChat(ctx, "j", "", time.Time{}, 1); err != nil || len(res) != 1 {
		t.Fatalf("conversión después del relevo: %v %v", res, err)
	}
	if !second.ReadReceiptsHidden(ctx) {
		t.Fatal("después del relevo debería consultar al cliente")
	}

	// Una tercera no se la saca.
	third := &relay{}
	defer third.Close()
	if err := third.start(ctx, lockAcquire(path, &fakeSession{}), time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if third.Ready() == nil || second.Ready() != nil {
		t.Fatal("dos instancias con la conexión a la vez")
	}
}

func TestRelayStartErrorsAndStates(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Un error en el primer intento es fatal.
	boom := errors.New("boom")
	r := &relay{}
	if err := r.start(ctx, func(context.Context) (*active, error) { return nil, boom }, time.Millisecond); !errors.Is(err, boom) {
		t.Fatalf("%v", err)
	}

	// Con el lock pero sin cuenta vinculada: explica eso, no lo otro.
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
		t.Fatal("envió sin cuenta vinculada")
	}
	r.Close()
	if !sess.closed {
		t.Fatal("Close no cerró el cliente")
	}

	// Sin conversor configurado.
	r = &relay{}
	r.set(&active{client: &fakeSession{}})
	if _, err := r.ConvertChat(ctx, "j", "", time.Time{}, 1); err == nil || errors.Is(err, mcpserver.ErrNoSender) {
		t.Fatalf("%v", err)
	}

	// Un error al reintentar no corta el relevo; al cancelar, deja de intentar.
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
	waitFor(t, "relevo tras errores", func() bool { return r.Ready() == nil })
	cancel2()
	r.Close()
}

func TestTakeOverMovesTheConnectionAndTellsTheOldSession(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	path := filepath.Join(t.TempDir(), "wa-mcp.lock")
	s1, s2 := &fakeSession{}, &fakeSession{}

	// El intervalo largo de la primera muestra que no se la vuelve a quitar
	// enseguida a la segunda.
	first := &relay{}
	defer first.Close()
	if err := first.start(ctx, lockAcquire(path, s1), time.Hour); err != nil {
		t.Fatal(err)
	}
	second := &relay{
		holderName: func() string { return `"tarea-uno" (pid 1)` },
		// En tests no hay señales: se suelta directo.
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
		t.Fatalf("debería nombrar a quien la tiene y ofrecer take_over: %v", err)
	}

	msg, err := second.TakeOver(ctx)
	if err != nil || !strings.Contains(msg, "tarea-uno") {
		t.Fatalf("take_over: %q %v", msg, err)
	}
	if closed, _ := s1.state(); second.Ready() != nil || !closed {
		t.Fatal("la conexión no pasó a la segunda")
	}
	if _, err := second.SendText(ctx, "j", "hola"); err != nil {
		t.Fatalf("envío después de take_over: %v", err)
	}
	// La primera ya no envía y dice quién se la sacó.
	_, err = first.SendText(ctx, "j", "hola")
	if !errors.Is(err, mcpserver.ErrNoSender) || !strings.Contains(err.Error(), `"tarea-dos" took over`) {
		t.Fatalf("la sesión vieja: %v", err)
	}

	// Con la conexión, take_over no hace nada.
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

	// Sin relevo activo configurado.
	r := &relay{}
	defer r.Close()
	if err := r.start(ctx, lockAcquire(path, &fakeSession{}), time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := r.TakeOver(ctx); err == nil {
		t.Fatal("sin askRelease debería fallar")
	}
	// La otra no suelta: se rinde a tiempo y lo dice.
	old := takeOverWait
	takeOverWait = 30 * time.Millisecond
	defer func() { takeOverWait = old }()
	r.askRelease = func() (string, error) { return "terca", nil }
	if _, err := r.TakeOver(ctx); err == nil || !strings.Contains(err.Error(), "terca did not release") {
		t.Fatalf("%v", err)
	}
	// Versión vieja que no sabe soltar.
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
		t.Fatalf("vacío: %+v %v", h, err)
	}
	// Una versión vieja deja el archivo vacío: no se le manda nada.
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
	// Un PID que no es wa-mcp no recibe señales.
	if isWaMCP(os.Getpid()) || isWaMCP(0) {
		t.Fatal("isWaMCP aceptó un proceso que no es wa-mcp")
	}
	if _, err := askRelease(path, "yo"); err == nil || !strings.Contains(err.Error(), "not a running wa-mcp") {
		t.Fatalf("%v", err)
	}
	// El pedido de relevo se lee una vez y se borra.
	os.WriteFile(requestPath(path), []byte("tarea-y\n"), 0o600)
	if by := takeRequest(path); by != "tarea-y" {
		t.Fatal(by)
	}
	if by := takeRequest(path); by != "another session" {
		t.Fatal(by)
	}
}

// TestHelperProcess no es un test: es el proceso que hace de otra
// instancia en TestAskReleaseSignalsARealProcess.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("WA_MCP_HELPER") != "1" {
		t.Skip("solo corre como proceso auxiliar")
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

// Con un proceso de verdad llamado wa-mcp: se lo reconoce y le llega la
// señal. Corre igual en Linux y en macOS, que no tiene /proc.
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
		t.Fatalf("el proceso auxiliar no arrancó: %q %v", line, err)
	}
	pid := cmd.Process.Pid
	if !isWaMCP(pid) {
		name, err := processName(pid)
		t.Fatalf("no reconoció a wa-mcp: %q %v", name, err)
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
		t.Fatalf("la señal no llegó: %v", err)
	}
	if by := takeRequest(path); by != "tarea-dos" {
		t.Fatal(by)
	}
	if isWaMCP(pid) {
		t.Fatal("reconoció a un proceso que ya terminó")
	}
}

func TestSessionLinked(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "session.db")
	if ok, err := sessionLinked(path); ok || err != nil {
		t.Fatalf("sin archivo: %v %v", ok, err)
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
		t.Fatalf("sin tabla: %v %v", ok, err)
	}
	// Desvinculado: la tabla existe, vacía, y el archivo tiene datos.
	if _, err := db.Exec("CREATE TABLE whatsmeow_device (jid TEXT)"); err != nil {
		t.Fatal(err)
	}
	if ok, err := sessionLinked(path); ok || err != nil {
		t.Fatalf("desvinculado: %v %v", ok, err)
	}
	if _, err := db.Exec("INSERT INTO whatsmeow_device VALUES ('1@s.whatsapp.net')"); err != nil {
		t.Fatal(err)
	}
	if ok, err := sessionLinked(path); !ok || err != nil {
		t.Fatalf("vinculado: %v %v", ok, err)
	}
}

// Un argumento suelto corta la lectura de opciones: lo que viene después
// (por ejemplo --read-only) se perdería sin aviso.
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
		t.Fatalf("debería rechazar el argumento suelto: %v", err)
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
	// Uno más corto no deja restos del anterior.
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
		t.Fatalf("al soltar el lock no debería quedar a quién pedirle la conexión: %q", b)
	}
}
