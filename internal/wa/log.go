package wa

import (
	"fmt"
	"io"
	"sync"
	"time"

	waLog "go.mau.fi/whatsmeow/util/log"
)

// logger escribe solo advertencias y errores, y nunca en stdout: en
// `serve` stdout es el canal del protocolo MCP.
type logger struct {
	mu     *sync.Mutex
	out    io.Writer
	module string
}

func newLogger(out io.Writer, module string) waLog.Logger {
	if out == nil {
		out = io.Discard
	}
	return &logger{mu: &sync.Mutex{}, out: out, module: module}
}

func (l *logger) write(level, msg string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(l.out, "%s [%s %s] %s\n", time.Now().Format("15:04:05"), l.module, level, fmt.Sprintf(msg, args...))
}

func (l *logger) Warnf(msg string, args ...any)  { l.write("WARN", msg, args...) }
func (l *logger) Errorf(msg string, args ...any) { l.write("ERROR", msg, args...) }
func (l *logger) Infof(string, ...any)           {}
func (l *logger) Debugf(string, ...any)          {}
func (l *logger) Sub(module string) waLog.Logger {
	return &logger{mu: l.mu, out: l.out, module: l.module + "/" + module}
}
