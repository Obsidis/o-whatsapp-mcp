// wa-mcp: local WhatsApp MCP server. No HTTP and no open ports.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/obsidis/o-whatsapp-mcp/internal/config"
	"github.com/obsidis/o-whatsapp-mcp/internal/demo"
	"github.com/obsidis/o-whatsapp-mcp/internal/guard"
	"github.com/obsidis/o-whatsapp-mcp/internal/mcpserver"
	"github.com/obsidis/o-whatsapp-mcp/internal/store"
	"github.com/obsidis/o-whatsapp-mcp/internal/wa"
)

var usage = `wa-mcp ` + mcpserver.Version + `: local WhatsApp MCP server (stdio only, no open ports)

Usage:
  wa-mcp login [--data-dir DIR]
      Shows a QR code and links this machine as a WhatsApp device.

  wa-mcp serve [--data-dir DIR] [--read-only] [--max-age-days N] [--max-sends-per-minute N]
      Syncs messages and serves MCP over stdio.
      --read-only               no tool that sends, marks as read or takes the connection
      --max-age-days N          only expose chats and messages from the last N days (0: no limit)
      --max-sends-per-minute N  send rate limit (default 5)
      --transcribe-cmd CMD      local program that turns a voice note into text
      --describe-image-cmd CMD  local program that turns an image into text
      Setting either one adds the "transcribe" tool. Nothing is downloaded or
      converted until that tool is called for a chat.
      CMD is a program plus fixed arguments. It gets the file path as its last
      argument and must print the text on stdout. No shell is involved: for
      anything complex, point it at a script. CMD is split on spaces, so the
      program path cannot contain them. The file is deleted afterwards
      and only the text is stored.
      --convert-automatically   also convert new attachments in the background (off by default)
      --media-max-age-days N    with --convert-automatically, only the last N days (default 14)

  wa-mcp demo [--data-dir DIR] [--read-only] [--max-age-days N]
      Serves MCP over made-up chats with simulated sending.
      Never connects to WhatsApp and never touches your real data.

Data lives in ~/.local/share/wa-mcp (directory 0700, files 0600).
The demo uses ~/.local/share/wa-mcp-demo.
`

// maxAgeDaysCap keeps the count in nanoseconds from overflowing.
const maxAgeDaysCap = 36500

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

// parseFlags rejects stray arguments. The flag package stops reading at
// the first one that is not an option, so an extra one would silently
// turn off everything after it (for example --read-only).
func parseFlags(fs *flag.FlagSet, args []string) error {
	fs.Parse(args)
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q: every option after it would be ignored. "+
			"Options that take a value need it as a single argument", fs.Arg(0))
	}
	return nil
}

func dataDirFlag(fs *flag.FlagSet) *string {
	def, _ := config.DefaultDir()
	return fs.String("data-dir", def, "data directory")
}

type readFlags struct {
	readOnly   *bool
	maxAgeDays *int
}

func addReadFlags(fs *flag.FlagSet) readFlags {
	return readFlags{
		readOnly:   fs.Bool("read-only", false, "do not expose send_message"),
		maxAgeDays: fs.Int("max-age-days", 0, "only expose the last N days (0: no limit)"),
	}
}

func (f readFlags) options() (mcpserver.Options, error) {
	if *f.maxAgeDays < 0 || *f.maxAgeDays > maxAgeDaysCap {
		return mcpserver.Options{}, fmt.Errorf("--max-age-days must be between 0 and %d", maxAgeDaysCap)
	}
	return mcpserver.Options{
		ReadOnly: *f.readOnly,
		MaxAge:   time.Duration(*f.maxAgeDays) * 24 * time.Hour,
	}, nil
}

// readBlocklist reads the blocklist. A line that cannot be understood
// stops the startup: it is better not to start than to expose a chat
// the user believes is excluded.
func readBlocklist(paths config.Paths) ([]string, error) {
	jids, bad, err := guard.ReadList(paths.Blocklist)
	if err != nil {
		return nil, fmt.Errorf("cannot read the blocklist: %w", err)
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("%s: cannot understand line(s) %v. Each line must be a phone number with country code or a JID, "+
			"with comments after #. Refusing to start so that no chat you meant to exclude is exposed", paths.Blocklist, bad)
	}
	return jids, nil
}

// tryLock takes the exclusive lock of the WhatsApp session. The returned
// file must stay open for as long as the process runs.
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

// openLinked opens the WhatsApp session and applies the blocklist,
// extended with the other form (phone or LID) of each number. Only the
// process that holds the lock calls it.
func openLinked(ctx context.Context, paths config.Paths, st *store.Store) (*wa.Client, error) {
	blocked, err := readBlocklist(paths)
	if err != nil {
		return nil, err
	}
	client, err := wa.Open(ctx, store.DSN(paths.SessionDB), st, os.Stderr)
	if err != nil {
		return nil, err
	}
	if err := st.SetBlocklist(ctx, client.ExpandJIDs(ctx, blocked)); err != nil {
		client.Close()
		return nil, err
	}
	return client, nil
}

func runLogin(args []string) error {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	dir := dataDirFlag(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}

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
		lock, err = loginTakeLock(paths)
		if err != nil || lock == nil {
			return err
		}
	}
	defer releaseLock(lock)
	if err := writeHolder(lock, holder{PID: os.Getpid(), Session: "wa-mcp login"}); err != nil {
		fmt.Fprintln(os.Stderr, "wa-mcp: could not write the lock owner:", err)
	}

	st, err := store.Open(ctx, store.DSN(paths.MessagesDB))
	if err != nil {
		return err
	}
	defer st.Close()
	if err := refuseDemoData(ctx, st, paths); err != nil {
		return err
	}
	client, err := openLinked(ctx, paths, st)
	if err != nil {
		return err
	}
	defer client.Close()

	err = client.Login(ctx, os.Stdout)
	if errors.Is(err, wa.ErrAlreadyLinked) {
		fmt.Println("A session is already linked in", paths.Dir)
		fmt.Println("To link again, log this device out from your phone (Linked devices) and delete session.db.")
		return nil
	}
	return err
}

// loginTakeLock handles login when another session holds the lock. If the
// account is linked there is nothing to do. If not, it asks that session
// for the connection (which it cannot use without an account) and waits
// for the lock. (nil, nil): no login is needed.
func loginTakeLock(paths config.Paths) (*os.File, error) {
	who := "another Claude Code session"
	if h, err := readHolder(paths.Lock); err == nil && h.PID != 0 {
		who = "the session " + h.String()
	}
	linked, err := sessionLinked(paths.SessionDB)
	if err != nil {
		return nil, fmt.Errorf("cannot check whether WhatsApp is linked: %w", err)
	}
	if linked {
		fmt.Printf("WhatsApp is already linked and %s is using it. You do not need to log in.\n", who)
		fmt.Println("To link again, close that session first.")
		return nil, nil
	}
	fmt.Printf("WhatsApp is not linked. Asking %s to release the session so you can log in...\n", who)
	if _, err := askRelease(paths.Lock, "wa-mcp login"); err != nil {
		return nil, fmt.Errorf("%w\nClose that Claude Code session and run `wa-mcp login` again", err)
	}
	deadline := time.Now().Add(takeOverWait)
	for time.Now().Before(deadline) {
		lock, ok, err := tryLock(paths.Lock)
		if err != nil {
			return nil, err
		}
		if ok {
			return lock, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil, fmt.Errorf("%s did not release the session; close it and run `wa-mcp login` again", who)
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	dir := dataDirFlag(fs)
	maxSends := fs.Int("max-sends-per-minute", guard.DefaultMaxPerMinute, "send rate limit")
	rf := addReadFlags(fs)
	transcribeCmd := fs.String("transcribe-cmd", "", "local program that turns a voice note into text")
	describeCmd := fs.String("describe-image-cmd", "", "local program that turns an image into text")
	mediaDays := fs.Int("media-max-age-days", 14, "with --convert-automatically, only the last N days")
	autoConvert := fs.Bool("convert-automatically", false, "also convert new attachments in the background")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *maxSends < 1 {
		return errors.New("--max-sends-per-minute must be at least 1")
	}
	if *mediaDays < 1 || *mediaDays > maxAgeDaysCap {
		return fmt.Errorf("--media-max-age-days must be between 1 and %d", maxAgeDaysCap)
	}
	opts, err := rf.options()
	if err != nil {
		return err
	}
	// No shell: the value is split on spaces into program and arguments.
	media := wa.MediaConfig{
		AudioCmd: strings.Fields(*transcribeCmd),
		ImageCmd: strings.Fields(*describeCmd),
		MaxAge:   time.Duration(*mediaDays) * 24 * time.Hour,
	}
	for _, argv := range [][]string{media.AudioCmd, media.ImageCmd} {
		if len(argv) == 0 {
			continue
		}
		found, err := exec.LookPath(argv[0])
		if err != nil {
			return fmt.Errorf("cannot find the program %q: %w", argv[0], err)
		}
		// The program runs from another directory: the path is made absolute
		// so that it is the same one that was found here.
		if argv[0], err = filepath.Abs(found); err != nil {
			return err
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	paths, err := config.Prepare(*dir)
	if err != nil {
		return err
	}
	// Validate the list before opening anything, with or without the lock.
	if _, err := readBlocklist(paths); err != nil {
		return err
	}
	st, err := store.Open(ctx, store.DSN(paths.MessagesDB))
	if err != nil {
		return err
	}
	defer st.Close()
	if err := refuseDemoData(ctx, st, paths); err != nil {
		return err
	}
	g := guard.New(paths.Allowlist, paths.SendLog, *maxSends)

	// stdout belongs to the MCP protocol: all diagnostics go to stderr.
	media.TmpDir = filepath.Join(paths.Dir, "tmp")
	acquire := func(ctx context.Context) (*active, error) {
		lock, ok, err := tryLock(paths.Lock)
		if err != nil || !ok {
			// Without the lock the session is not opened: the instance that
			// holds it has already applied the blocklist.
			return nil, err
		}
		// As soon as the lock is taken, so that the others name its holder
		// correctly while this one opens the session.
		if err := writeHolder(lock, holder{PID: os.Getpid(), Session: sessionName()}); err != nil {
			fmt.Fprintln(os.Stderr, "wa-mcp: could not write the lock owner:", err)
		}
		// On taking the connection the list is read and applied again.
		client, err := openLinked(ctx, paths, st)
		if err != nil {
			releaseLock(lock)
			return nil, err
		}
		// Only how to download the attachments that will be converted is
		// stored. What is left from other kinds is dropped after the cutoff:
		// until then another session can convert it.
		client.SetMediaKinds(media.Kinds())
		if err := st.DropMediaKeys(ctx, media.Kinds(), time.Now().Add(-time.Duration(*mediaDays)*24*time.Hour)); err != nil {
			client.Close()
			releaseLock(lock)
			return nil, err
		}
		a := &active{lock: heldLock{lock}, client: client}
		if !client.Linked() {
			fmt.Fprintln(os.Stderr, "wa-mcp: no linked session; run `wa-mcp login`. Starting without a connection")
			a.notReady = reasonNotLinked
			return a, nil
		}
		if err := client.Connect(); err != nil {
			// We keep serving what is on disk; the client retries.
			fmt.Fprintln(os.Stderr, "wa-mcp: could not connect to WhatsApp:", err)
		}
		if media.Enabled() {
			// On demand: the transcribe tool. Nothing is downloaded or
			// converted until it is called.
			if conv := client.NewMediaConverter(media); conv != nil {
				a.conv = conv
			}
			// In the background only if explicitly requested.
			if *autoConvert {
				// Ends when this instance releases the connection.
				mctx, cancel := context.WithCancel(ctx)
				a.stop = cancel
				go client.RunMedia(mctx, media)
			}
		}
		return a, nil
	}
	me := sessionName()
	rl := &relay{
		askRelease: func() (string, error) {
			h, err := askRelease(paths.Lock, me)
			return h.String(), err
		},
		holderName: func() string {
			h, err := readHolder(paths.Lock)
			if err != nil || h.PID == 0 || h.PID == os.Getpid() || !isWaMCP(h.PID) {
				return ""
			}
			return h.String()
		},
	}
	defer rl.Close()
	// Another session asks for the connection with take_over: it is released
	// and reading goes on. The signal only comes from the same user's processes.
	usr1 := make(chan os.Signal, 1)
	signal.Notify(usr1, syscall.SIGUSR1)
	defer signal.Stop(usr1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-usr1:
				rl.release(takeRequest(paths.Lock))
			}
		}
	}()
	if err := rl.start(ctx, acquire, relayInterval); err != nil {
		return err
	}
	var sender mcpserver.Sender
	if !opts.ReadOnly {
		sender = rl
	}
	if media.Enabled() {
		opts.Media = rl
	}
	opts.TakeOver = rl

	srv := mcpserver.New(st, g, sender, opts)
	if err := srv.Run(ctx, &mcp.StdioTransport{}); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// refuseDemoData prevents using a directory seeded by the demo with a
// real account: it would mix made-up chats with real ones.
func refuseDemoData(ctx context.Context, st *store.Store, paths config.Paths) error {
	ok, err := demo.IsDemo(ctx, st)
	if err != nil {
		return err
	}
	if ok {
		return fmt.Errorf("%s holds demo data: use a different --data-dir for a real account", paths.Dir)
	}
	return nil
}

// sameDir compares two directories, resolving symbolic links.
func sameDir(a, b string) bool {
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	if errA != nil || errB != nil {
		return a == b
	}
	return ra == rb
}

// runDemo serves MCP over a database of made-up chats. It never opens
// the WhatsApp session: sending is simulated.
func runDemo(args []string) error {
	fs := flag.NewFlagSet("demo", flag.ExitOnError)
	real, _ := config.DefaultDir()
	def := ""
	if real != "" {
		def = real + "-demo"
	}
	dir := fs.String("data-dir", def, "demo data directory")
	rf := addReadFlags(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	opts, err := rf.options()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if abs, err := filepath.Abs(*dir); err == nil && sameDir(abs, real) {
		return errors.New("the demo cannot use the real data directory")
	}
	paths, err := config.Prepare(*dir)
	if err != nil {
		return err
	}
	if fi, err := os.Stat(paths.SessionDB); err == nil && fi.Size() > 0 {
		return fmt.Errorf("%s holds a WhatsApp session: the demo only runs in a directory without one", paths.Dir)
	}
	blocked, err := readBlocklist(paths)
	if err != nil {
		return err
	}
	st, err := store.Open(ctx, store.DSN(paths.MessagesDB))
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.SetBlocklist(ctx, blocked); err != nil {
		return err
	}
	switch err := demo.Seed(ctx, st, time.Now()); {
	case err == nil:
		fmt.Fprintln(os.Stderr, "wa-mcp: demo data created in", paths.Dir)
	case errors.Is(err, demo.ErrNotEmpty):
		// Already seeded: it is reused, but only if the demo seeded it.
		// A database with real messages is neither served nor touched.
		if ok, err := demo.Adopt(ctx, st); err != nil {
			return err
		} else if !ok {
			return fmt.Errorf("%s holds messages that the demo did not create: the demo only runs on its own data. "+
				"Use another --data-dir", paths.Dir)
		}
	default:
		return err
	}
	fmt.Fprintln(os.Stderr, "wa-mcp: DEMO MODE, made-up chats and simulated sending")

	var sender mcpserver.Sender
	if !opts.ReadOnly {
		sender = &demo.Sender{Store: st}
	}
	g := guard.New(paths.Allowlist, paths.SendLog, guard.DefaultMaxPerMinute)
	srv := mcpserver.New(st, g, sender, opts)
	if err := srv.Run(ctx, &mcp.StdioTransport{}); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}
