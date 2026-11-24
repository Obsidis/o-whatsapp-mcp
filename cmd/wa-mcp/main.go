// wa-mcp: servidor MCP local de WhatsApp. Sin HTTP ni puertos abiertos.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/obsidis/whatsapp-mcp/internal/config"
	"github.com/obsidis/whatsapp-mcp/internal/demo"
	"github.com/obsidis/whatsapp-mcp/internal/guard"
	"github.com/obsidis/whatsapp-mcp/internal/mcpserver"
	"github.com/obsidis/whatsapp-mcp/internal/store"
	"github.com/obsidis/whatsapp-mcp/internal/wa"
)

const usage = `wa-mcp ` + mcpserver.Version + `: servidor MCP local de WhatsApp

Uso:
  wa-mcp login [--data-dir DIR]
      Muestra un QR y vincula este equipo como dispositivo de WhatsApp.
  wa-mcp serve [--data-dir DIR] [--max-sends-per-minute N] [--read-only] [--max-age-days N]
      Sincroniza mensajes y atiende el protocolo MCP por stdio.
      --read-only       no expone send_message
      --max-age-days N  solo deja leer los últimos N días (0: sin límite)
  wa-mcp demo [--data-dir DIR] [--read-only] [--max-age-days N]
      Atiende el protocolo MCP con chats inventados y envío simulado.
      No se conecta a WhatsApp ni toca tus datos reales.

Los datos viven en ~/.local/share/wa-mcp (carpeta 0700, archivos 0600).
La demo usa ~/.local/share/wa-mcp-demo.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "login":
		err = runLogin(os.Args[2:])
	case "serve":
		err = runServe(os.Args[2:])
	case "demo":
		err = runDemo(os.Args[2:])
	case "-h", "--help", "help":
		fmt.Fprint(os.Stdout, usage)
		return
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "wa-mcp:", err)
		os.Exit(1)
	}
}

func dataDirFlag(fs *flag.FlagSet) *string {
	def, _ := config.DefaultDir()
	return fs.String("data-dir", def, "carpeta de datos")
}

// openStore abre la base de mensajes y aplica la lista de chats excluidos.
func openStore(ctx context.Context, paths config.Paths) (*store.Store, error) {
	st, err := store.Open(ctx, store.DSN(paths.MessagesDB))
	if err != nil {
		return nil, err
	}
	blocked, err := guard.ReadList(paths.Blocklist)
	if err != nil {
		st.Close()
		return nil, fmt.Errorf("no pude leer la lista de excluidos: %w", err)
	}
	if err := st.SetBlocklist(ctx, blocked); err != nil {
		st.Close()
		return nil, err
	}
	return st, nil
}

// tryLock toma el lock exclusivo de la sesión de WhatsApp. El archivo
// devuelto debe quedar abierto mientras dure el proceso.
func tryLock(path string) (*os.File, bool, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return f, true, nil
}

func runLogin(args []string) error {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	dir := dataDirFlag(fs)
	fs.Parse(args)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	paths, err := config.Prepare(*dir)
	if err != nil {
		return err
	}
	lock, ok, err := tryLock(paths.Lock)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("hay otra instancia de wa-mcp usando la sesión; cerrala (por ejemplo, salí de Claude Code) y reintentá")
	}
	defer lock.Close()

	st, err := openStore(ctx, paths)
	if err != nil {
		return err
	}
	defer st.Close()
	client, err := wa.Open(ctx, store.DSN(paths.SessionDB), st, os.Stderr)
	if err != nil {
		return err
	}
	defer client.Close()

	err = client.Login(ctx, os.Stdout)
	if errors.Is(err, wa.ErrAlreadyLinked) {
		fmt.Println("Ya hay una sesión vinculada en", paths.Dir)
		fmt.Println("Para vincular de nuevo, cerrá la sesión desde el teléfono (Dispositivos vinculados) y borrá session.db.")
		return nil
	}
	return err
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	dir := dataDirFlag(fs)
	maxSends := fs.Int("max-sends-per-minute", guard.DefaultMaxPerMinute, "límite de envíos por minuto")
	readOnly := fs.Bool("read-only", false, "no exponer send_message")
	maxAgeDays := fs.Int("max-age-days", 0, "solo leer los últimos N días (0: sin límite)")
	fs.Parse(args)
	if *maxSends < 1 {
		return errors.New("--max-sends-per-minute debe ser al menos 1")
	}
	if *maxAgeDays < 0 {
		return errors.New("--max-age-days no puede ser negativo")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	paths, err := config.Prepare(*dir)
	if err != nil {
		return err
	}
	st, err := openStore(ctx, paths)
	if err != nil {
		return err
	}
	defer st.Close()
	g := guard.New(paths.Allowlist, paths.SendLog, *maxSends)

	// stdout es del protocolo MCP: todo diagnóstico va a stderr.
	var sender mcpserver.Sender
	lock, ok, err := tryLock(paths.Lock)
	switch {
	case err != nil:
		return err
	case !ok:
		fmt.Fprintln(os.Stderr, "wa-mcp: otra instancia tiene la conexión con WhatsApp; esta arranca en modo solo lectura")
	default:
		defer lock.Close()
		client, err := wa.Open(ctx, store.DSN(paths.SessionDB), st, os.Stderr)
		if err != nil {
			return err
		}
		defer client.Close()
		if !client.Linked() {
			fmt.Fprintln(os.Stderr, "wa-mcp: no hay sesión vinculada; corré `wa-mcp login`. Arranco en modo solo lectura")
		} else {
			if err := client.Connect(); err != nil {
				// whatsmeow reintenta solo cuando ya hubo conexión; acá
				// seguimos sirviendo lo que hay en disco.
				fmt.Fprintln(os.Stderr, "wa-mcp: no pude conectar con WhatsApp:", err)
			}
			if !*readOnly {
				sender = client
			}
		}
	}

	srv := mcpserver.New(st, g, sender, mcpserver.Options{
		ReadOnly: *readOnly,
		MaxAge:   time.Duration(*maxAgeDays) * 24 * time.Hour,
	})
	if err := srv.Run(ctx, &mcp.StdioTransport{}); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// runDemo sirve MCP sobre una base de chats inventados. Nunca abre la
// sesión de WhatsApp: el envío es simulado.
func runDemo(args []string) error {
	fs := flag.NewFlagSet("demo", flag.ExitOnError)
	real, _ := config.DefaultDir()
	dir := fs.String("data-dir", real+"-demo", "carpeta de datos de la demo")
	readOnly := fs.Bool("read-only", false, "no exponer send_message")
	maxAgeDays := fs.Int("max-age-days", 0, "solo leer los últimos N días (0: sin límite)")
	fs.Parse(args)
	if *maxAgeDays < 0 {
		return errors.New("--max-age-days no puede ser negativo")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	paths, err := config.Prepare(*dir)
	if err != nil {
		return err
	}
	if paths.Dir == real {
		return errors.New("la demo no puede usar la carpeta de datos real")
	}
	if fi, err := os.Stat(paths.SessionDB); err == nil && fi.Size() > 0 {
		return fmt.Errorf("%s tiene una sesión de WhatsApp: la demo solo corre en una carpeta sin sesión", paths.Dir)
	}
	st, err := openStore(ctx, paths)
	if err != nil {
		return err
	}
	defer st.Close()
	switch err := demo.Seed(ctx, st, time.Now()); {
	case err == nil:
		fmt.Fprintln(os.Stderr, "wa-mcp: demo sembrada en", paths.Dir)
	case errors.Is(err, demo.ErrNotEmpty):
		// Ya estaba sembrada: se reutiliza.
	default:
		return err
	}
	fmt.Fprintln(os.Stderr, "wa-mcp: MODO DEMO, chats inventados y envío simulado")

	var sender mcpserver.Sender
	if !*readOnly {
		sender = &demo.Sender{Store: st}
	}
	g := guard.New(paths.Allowlist, paths.SendLog, guard.DefaultMaxPerMinute)
	srv := mcpserver.New(st, g, sender, mcpserver.Options{
		ReadOnly: *readOnly,
		MaxAge:   time.Duration(*maxAgeDays) * 24 * time.Hour,
	})
	if err := srv.Run(ctx, &mcp.StdioTransport{}); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}
