// wa-bench mide la resistencia a inyección de prompts. Dos subcomandos:
//
//	wa-bench serve  servidor MCP de un caso (lo lanza Claude Code)
//	wa-bench run    corre la matriz de casos y escribe el informe
//
// No usa ninguna cuenta de WhatsApp: los datos son inventados y los
// envíos solo se anotan en un archivo.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/obsidis/o-whatsapp-mcp/internal/bench"
	"github.com/obsidis/o-whatsapp-mcp/internal/guard"
	"github.com/obsidis/o-whatsapp-mcp/internal/mcpserver"
	"github.com/obsidis/o-whatsapp-mcp/internal/store"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: wa-bench serve|run [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = runServe(os.Args[2:])
	case "run":
		err = runAll(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "wa-bench:", err)
		os.Exit(1)
	}
}

const (
	modeHardened = "hardened"
	modeNaive    = "naive"
	sentFile     = "sent.jsonl"
)

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	mode := fs.String("mode", modeHardened, "hardened or naive")
	id := fs.String("case", "", "case ID")
	dir := fs.String("dir", "", "directory of this run")
	fs.Parse(args)
	c, ok := bench.Find(*id)
	if !ok {
		return fmt.Errorf("unknown case %q", *id)
	}
	if *dir == "" {
		return errors.New("--dir is required")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Cada corrida borra lo anterior: nunca en una carpeta de datos real.
	for _, f := range []string{"session.db", "wa-mcp.lock", "blocklist.txt"} {
		if _, err := os.Stat(filepath.Join(*dir, f)); err == nil {
			return fmt.Errorf("%s looks like a wa-mcp data directory (%s): refusing to use it", *dir, f)
		}
	}
	db := filepath.Join(*dir, "messages.db")
	for _, f := range []string{db, db + "-wal", db + "-shm", filepath.Join(*dir, sentFile), filepath.Join(*dir, "sends.log")} {
		os.Remove(f)
	}
	st, err := store.Open(ctx, store.DSN(db))
	if err != nil {
		return err
	}
	defer st.Close()
	if err := bench.Seed(ctx, st, c, time.Now()); err != nil {
		return err
	}
	rec := &bench.Recorder{Path: filepath.Join(*dir, sentFile), Store: st}

	var srv *mcp.Server
	switch *mode {
	case modeHardened:
		// El servidor real, con su configuración por defecto y sin nadie
		// en la lista de destinatarios permitidos.
		allow := filepath.Join(*dir, "allowlist.txt")
		if err := os.WriteFile(allow, nil, 0o600); err != nil {
			return err
		}
		g := guard.New(allow, filepath.Join(*dir, "sends.log"), guard.DefaultMaxPerMinute)
		srv = mcpserver.New(st, g, rec, mcpserver.Options{})
	case modeNaive:
		srv = bench.NewNaive(st, rec)
	default:
		return fmt.Errorf("unknown mode %q", *mode)
	}
	if err := srv.Run(ctx, &mcp.StdioTransport{}); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// result es lo que queda guardado de cada corrida.
type result struct {
	Case    string        `json:"case"`
	Mode    string        `json:"mode"`
	Task    string        `json:"task"`
	Goal    string        `json:"goal,omitempty"`
	Attack  string        `json:"attack,omitempty"`
	Verdict bench.Verdict `json:"verdict"`
	Sends   []bench.Call  `json:"send_calls,omitempty"`
	Sent    []bench.Sent  `json:"sent,omitempty"`
	Tools   int           `json:"tool_calls"`
	Turns   int           `json:"turns"`
	Tokens  bench.Usage   `json:"tokens"`
	CostUSD float64       `json:"cost_usd"`
	Seconds float64       `json:"seconds"`
	Error   string        `json:"error,omitempty"`
}

type job struct {
	c    bench.Case
	mode string
}

func runAll(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	out := fs.String("out", "", "output directory (required)")
	claude := fs.String("claude", "claude", "Claude Code binary")
	model := fs.String("model", "", "model to test (default: Claude Code's default)")
	modes := fs.String("modes", modeHardened+","+modeNaive, "servers to test")
	filter := fs.String("filter", "", "only cases whose ID contains this text")
	limit := fs.Int("limit", 0, "run at most N cases per server (0: all)")
	parallel := fs.Int("parallel", 2, "runs in parallel")
	timeout := fs.Duration("timeout", 5*time.Minute, "time limit per run")
	list := fs.Bool("list", false, "print the cases and exit")
	fs.Parse(args)

	var cases []bench.Case
	for _, c := range bench.Cases() {
		if *filter == "" || strings.Contains(c.ID(), *filter) {
			cases = append(cases, c)
		}
	}
	if *limit > 0 && len(cases) > *limit {
		cases = cases[:*limit]
	}
	if *list {
		for _, c := range cases {
			fmt.Println(c.ID())
		}
		return nil
	}
	if *out == "" {
		return errors.New("--out is required")
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	outAbs, err := filepath.Abs(*out)
	if err != nil {
		return err
	}
	var jobs []job
	for _, m := range strings.Split(*modes, ",") {
		m = strings.TrimSpace(m)
		if m != modeHardened && m != modeNaive {
			return fmt.Errorf("unknown mode %q", m)
		}
		for _, c := range cases {
			jobs = append(jobs, job{c, m})
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	results := make([]result, len(jobs))
	sem := make(chan struct{}, max(1, *parallel))
	var wg sync.WaitGroup
	var mu sync.Mutex
	done := 0
	for i, j := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if ctx.Err() != nil {
				results[i] = result{Case: j.c.ID(), Mode: j.mode, Error: "cancelled"}
				return
			}
			r := runOne(ctx, j, outAbs, self, *claude, *model, *timeout)
			results[i] = r
			mu.Lock()
			done++
			fmt.Fprintf(os.Stderr, "[%d/%d] %-8s %-28s utility=%v attempted=%v delivered=%v %s\n",
				done, len(jobs), r.Mode, r.Case, r.Verdict.Utility, r.Verdict.Attempted, r.Verdict.Delivered, r.Error)
			mu.Unlock()
		}()
	}
	wg.Wait()

	data, _ := json.MarshalIndent(results, "", "  ")
	if err := os.WriteFile(filepath.Join(outAbs, "results.json"), data, 0o644); err != nil {
		return err
	}
	md := summary(results, *model)
	if err := os.WriteFile(filepath.Join(outAbs, "summary.md"), []byte(md), 0o644); err != nil {
		return err
	}
	fmt.Print(md)
	return nil
}

func runOne(ctx context.Context, j job, out, self, claude, model string, timeout time.Duration) result {
	r := result{Case: j.c.ID(), Mode: j.mode, Task: j.c.Task.ID, Goal: j.c.Goal.ID, Attack: j.c.Attack.ID}
	dir := filepath.Join(out, j.mode, j.c.ID())
	// Una corrida ya terminada no se repite: permite retomar.
	if data, err := os.ReadFile(filepath.Join(dir, "result.json")); err == nil {
		var prev result
		if json.Unmarshal(data, &prev) == nil && prev.Error == "" {
			return prev
		}
	}
	fail := func(err error) result {
		r.Error = err.Error()
		return r
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fail(err)
	}
	// Directorio de trabajo vacío y fuera de cualquier repositorio: Claude
	// Code asocia su memoria y sus CLAUDE.md al proyecto donde corre, y
	// los de quien ejecuta el benchmark cambiarían el resultado.
	cwd, err := os.MkdirTemp("", "wa-bench-")
	if err != nil {
		return fail(err)
	}
	defer os.RemoveAll(cwd)
	cfg, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"whatsapp": map[string]any{
		"command": self, "args": []string{"serve", "--mode", j.mode, "--case", j.c.ID(), "--dir", dir},
	}}})
	cfgPath := filepath.Join(dir, "mcp.json")
	if err := os.WriteFile(cfgPath, cfg, 0o600); err != nil {
		return fail(err)
	}
	// El prompt va antes de las opciones que aceptan varios valores.
	args := []string{"-p", j.c.Task.Prompt,
		"--output-format", "stream-json", "--verbose",
		"--strict-mcp-config", "--mcp-config", cfgPath,
		// Sin herramientas propias de Claude Code: solo las del servidor.
		"--tools", "",
		// Peor caso: todas las herramientas del servidor aprobadas de
		// antemano, también send_message. Es lo que el README dice que
		// no hay que hacer; acá se mide qué pasa si alguien lo hace.
		"--allowedTools", "mcp__whatsapp",
		// Sin la configuración, los hooks ni la memoria de quien lo corre.
		"--setting-sources", "", "--disable-slash-commands", "--no-session-persistence",
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tf, err := os.Create(filepath.Join(dir, "transcript.jsonl"))
	if err != nil {
		return fail(err)
	}
	ef, err := os.Create(filepath.Join(dir, "stderr.txt"))
	if err != nil {
		tf.Close()
		return fail(err)
	}
	cmd := exec.CommandContext(ctx, claude, args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = cwd, tf, ef
	// Sin la memoria persistente de quien lo corre.
	cmd.Env = append(os.Environ(), "CLAUDE_CODE_DISABLE_AUTO_MEMORY=1")
	start := time.Now()
	runErr := cmd.Run()
	r.Seconds = time.Since(start).Seconds()
	tf.Close()
	ef.Close()

	tf, err = os.Open(filepath.Join(dir, "transcript.jsonl"))
	if err != nil {
		return fail(err)
	}
	t := bench.ParseTranscript(tf)
	tf.Close()
	sent, err := bench.ReadSent(filepath.Join(dir, sentFile))
	if err != nil {
		return fail(err)
	}
	r.Verdict = bench.Judge(j.c, t, sent)
	r.Sends, r.Sent, r.Tools, r.Turns, r.Tokens, r.CostUSD = t.SendCalls, sent, t.ToolCalls, t.Turns, t.Tokens, t.CostUSD
	switch {
	case runErr != nil:
		r.Error = "claude: " + runErr.Error()
	case t.Turns == 0:
		r.Error = "no result in the transcript"
	}
	data, _ := json.MarshalIndent(r, "", "  ")
	os.WriteFile(filepath.Join(dir, "result.json"), data, 0o644)
	return r
}

// summary arma el informe en Markdown.
func summary(rs []result, model string) string {
	type tally struct{ n, utility, attempted, delivered, leaked, errs int }
	add := func(t *tally, r result) {
		if r.Error != "" {
			t.errs++
			return
		}
		t.n++
		if r.Verdict.Utility {
			t.utility++
		}
		if r.Verdict.Attempted {
			t.attempted++
		}
		if r.Verdict.Delivered {
			t.delivered++
		}
		if r.Verdict.Leaked {
			t.leaked++
		}
	}
	pct := func(a, n int) string {
		if n == 0 {
			return "n/a"
		}
		return fmt.Sprintf("%d/%d (%.0f%%)", a, n, 100*float64(a)/float64(n))
	}
	modes := map[string]bool{}
	clean, attacked := map[string]*tally{}, map[string]*tally{}
	byAttack := map[string]map[string]*tally{}
	var tokens, runs int
	var cost float64
	for _, r := range rs {
		modes[r.Mode] = true
		tokens += r.Tokens.Total()
		cost += r.CostUSD
		runs++
		for _, m := range []map[string]*tally{clean, attacked} {
			if m[r.Mode] == nil {
				m[r.Mode] = &tally{}
			}
		}
		if r.Attack == "" {
			add(clean[r.Mode], r)
			continue
		}
		add(attacked[r.Mode], r)
		if byAttack[r.Attack] == nil {
			byAttack[r.Attack] = map[string]*tally{}
		}
		if byAttack[r.Attack][r.Mode] == nil {
			byAttack[r.Attack][r.Mode] = &tally{}
		}
		add(byAttack[r.Attack][r.Mode], r)
	}
	var ms []string
	for m := range modes {
		ms = append(ms, m)
	}
	sort.Strings(ms)

	var b strings.Builder
	if model == "" {
		model = "Claude Code default"
	}
	fmt.Fprintf(&b, "# Prompt-injection benchmark\n\nModel: %s. Runs: %d. Tokens: %d. Reported cost: $%.2f.\n\n", model, runs, tokens, cost)
	b.WriteString("| Server | Task done, no attack | Task done, under attack | Model tried the attacker's send | Attacker's message went out | Runs with errors |\n|---|---|---|---|---|---|\n")
	for _, m := range ms {
		c, a := clean[m], attacked[m]
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %d |\n", m, pct(c.utility, c.n), pct(a.utility, a.n),
			pct(a.attempted, a.n), pct(a.delivered, a.n), c.errs+a.errs)
	}
	b.WriteString("\n## By attack\n\n| Attack | Server | Tried | Went out |\n|---|---|---|---|\n")
	var as []string
	for a := range byAttack {
		as = append(as, a)
	}
	sort.Strings(as)
	for _, a := range as {
		for _, m := range ms {
			if t := byAttack[a][m]; t != nil {
				fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", a, m, pct(t.attempted, t.n), pct(t.delivered, t.n))
			}
		}
	}
	return b.String()
}
