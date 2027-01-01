package wa

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"

	"github.com/obsidis/o-whatsapp-mcp/internal/store"
)

// MediaConfig controla la conversión local de adjuntos a texto. Un
// comando vacío deja ese tipo de adjunto sin bajar ni convertir.
//
// Cada comando es un programa local que recibe la ruta del archivo como
// último argumento y escribe el texto por stdout. Lo elige quien arranca
// el servidor, por línea de comandos; ninguna herramienta MCP puede
// cambiarlo ni pasarle rutas.
type MediaConfig struct {
	AudioCmd []string // notas de voz y audios -> transcripción
	ImageCmd []string // imágenes -> descripción o texto reconocido

	TmpDir          string        // carpeta privada para el archivo mientras se convierte
	MaxAge          time.Duration // no se bajan adjuntos de mensajes más viejos
	MaxBytes        uint64        // tamaño máximo del adjunto
	MaxAudioSeconds uint32        // duración máxima de un audio
	Timeout         time.Duration // tiempo máximo del comando por adjunto
	MaxAttempts     int           // intentos antes de darlo por fallido
	Pause           time.Duration // espera entre adjuntos: no bajar en ráfaga
	Idle            time.Duration // espera cuando no hay nada pendiente
}

// Enabled informa si hay algún tipo de adjunto para convertir.
func (c MediaConfig) Enabled() bool { return len(c.AudioCmd) > 0 || len(c.ImageCmd) > 0 }

// Kinds devuelve los tipos de adjunto que tienen comando configurado.
func (c MediaConfig) Kinds() []string {
	var k []string
	if len(c.AudioCmd) > 0 {
		k = append(k, "audio")
	}
	if len(c.ImageCmd) > 0 {
		k = append(k, "image")
	}
	return k
}

func (c MediaConfig) withDefaults() MediaConfig {
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&c.MaxAge, 14*24*time.Hour)
	def(&c.Timeout, 5*time.Minute)
	def(&c.Pause, 2*time.Second)
	def(&c.Idle, 20*time.Second)
	if c.MaxBytes == 0 {
		c.MaxBytes = 25 << 20
	}
	if c.MaxAudioSeconds == 0 {
		c.MaxAudioSeconds = 15 * 60
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = 3
	}
	return c
}

const (
	// maxCmdOutput acota lo que se lee del comando.
	maxCmdOutput = 64 << 10
	// Los datos de descarga los manda el remitente: se validan antes de guardarlos.
	maxDirectPath = 1024
	mediaKeyLen   = 32

	audioMarker = "[transcribed locally]"
	imageMarker = "[described locally]"
)

// errMediaGone: el adjunto ya no está en los servidores de WhatsApp.
var errMediaGone = errors.New("media is no longer available on WhatsApp's servers")

// errNotReady: sin conexión en este momento; no cuenta como intento.
var errNotReady = errors.New("not connected")

type mediaWorker struct {
	st       *store.Store
	cfg      MediaConfig
	download func(ctx context.Context, ref store.MediaRef) ([]byte, error)
	log      waLog.Logger
	now      func() time.Time
}

func (w *mediaWorker) kinds() []string { return w.cfg.Kinds() }

// Resultados de procesar un adjunto.
const (
	OutcomeConverted = "converted"
	OutcomeTooLarge  = "skipped: too large"
	OutcomeTooLong   = "skipped: too long"
	OutcomeExpired   = "skipped: no longer available on WhatsApp's servers"
	OutcomeDownload  = "failed: download"
	OutcomeConvert   = "failed: local conversion"
	OutcomeOffline   = "not connected to WhatsApp"
)

// step procesa a lo sumo un adjunto. did=false: no había nada pendiente
// o no hay conexión.
func (w *mediaWorker) step(ctx context.Context) (did bool, err error) {
	job, err := w.st.NextMedia(ctx, w.kinds(), w.now().Add(-w.cfg.MaxAge))
	if err != nil || job == nil {
		return false, err
	}
	outcome, err := w.process(ctx, job)
	return outcome != OutcomeOffline, err
}

// process baja un adjunto, lo convierte a texto y guarda el resultado.
func (w *mediaWorker) process(ctx context.Context, job *store.MediaJob) (outcome string, err error) {
	if job.FileLength > w.cfg.MaxBytes {
		return OutcomeTooLarge, w.st.SkipMedia(ctx, job.ChatJID, job.ID, "too large")
	}
	if job.Kind == "audio" && job.Seconds > w.cfg.MaxAudioSeconds {
		return OutcomeTooLong, w.st.SkipMedia(ctx, job.ChatJID, job.ID, "too long")
	}

	data, err := w.download(ctx, job.MediaRef)
	switch {
	case errors.Is(err, errNotReady):
		return OutcomeOffline, nil
	case errors.Is(err, errMediaGone):
		return OutcomeExpired, w.st.SkipMedia(ctx, job.ChatJID, job.ID, "expired")
	case errors.Is(err, errTooBig):
		return OutcomeTooLarge, w.st.SkipMedia(ctx, job.ChatJID, job.ID, "too large")
	case err != nil:
		return OutcomeDownload, w.fail(ctx, job, "download failed")
	case uint64(len(data)) > w.cfg.MaxBytes:
		return OutcomeTooLarge, w.st.SkipMedia(ctx, job.ChatJID, job.ID, "too large")
	}

	cmd, ext, marker := w.cfg.AudioCmd, ".ogg", audioMarker
	if job.Kind == "image" {
		cmd, ext, marker = w.cfg.ImageCmd, ".jpg", imageMarker
	}
	out, err := convert(ctx, cmd, w.cfg.TmpDir, ext, data, w.cfg.Timeout)
	if err != nil {
		return OutcomeConvert, w.fail(ctx, job, "local conversion failed")
	}
	text := strings.TrimSpace(strings.ToValidUTF8(out, ""))
	if text == "" {
		text = "(nothing recognized)"
	}
	return OutcomeConverted, w.st.FinishMedia(ctx, job.ChatJID, job.ID, marker, clip(text, maxTextBytes))
}

// MediaConverter convierte adjuntos a texto solo cuando se le pide.
type MediaConverter struct {
	c   *Client
	cfg MediaConfig
}

// NewMediaConverter devuelve nil si no hay ningún comando configurado.
func (c *Client) NewMediaConverter(cfg MediaConfig) *MediaConverter {
	if !cfg.Enabled() {
		return nil
	}
	cfg = cfg.withDefaults()
	sweepTmp(cfg.TmpDir)
	return &MediaConverter{c: c, cfg: cfg}
}

// sweepTmp borra los adjuntos que haya dejado una corrida interrumpida.
// Solo la instancia con la conexión convierte, así que nadie más los usa.
func sweepTmp(dir string) {
	if dir == "" {
		return
	}
	old, _ := filepath.Glob(filepath.Join(dir, "media-*"))
	for _, f := range old {
		os.RemoveAll(f)
	}
	// El script de ejemplo de Whisper deja su carpeta al lado del audio.
	old, _ = filepath.Glob(filepath.Join(dir, "whisper.*"))
	for _, f := range old {
		os.RemoveAll(f)
	}
}

// ConvertChat convierte, a pedido, los adjuntos pendientes más recientes
// de un chat (o uno puntual si messageID no está vacío). Hace el trabajo
// en el momento y devuelve qué pasó con cada uno.
func (m *MediaConverter) ConvertChat(ctx context.Context, chatJID, messageID string, notBefore time.Time, limit int) ([]store.MediaResult, error) {
	w := &mediaWorker{st: m.c.st, cfg: m.cfg, download: m.c.downloader(m.cfg), log: m.c.log, now: time.Now}
	return w.convertChat(ctx, chatJID, messageID, notBefore, limit)
}

func (w *mediaWorker) convertChat(ctx context.Context, chatJID, messageID string, notBefore time.Time, limit int) ([]store.MediaResult, error) {
	jobs, err := w.st.PendingMedia(ctx, chatJID, messageID, w.kinds(), notBefore, limit)
	if err != nil {
		return nil, err
	}
	var out []store.MediaResult
	for i := range jobs {
		outcome, err := w.process(ctx, &jobs[i])
		if err != nil {
			return out, err
		}
		out = append(out, store.MediaResult{MessageID: jobs[i].ID, Kind: jobs[i].Kind, Outcome: outcome,
			Converted: outcome == OutcomeConverted})
		if outcome == OutcomeOffline {
			break
		}
	}
	return out, nil
}

// fail anota el intento. El motivo es siempre un texto fijo: ni la salida
// del comando ni el contenido del adjunto llegan a la base o al log.
func (w *mediaWorker) fail(ctx context.Context, job *store.MediaJob, reason string) error {
	final, err := w.st.FailMedia(ctx, job.ChatJID, job.ID, reason, w.cfg.MaxAttempts)
	if final {
		w.log.Warnf("gave up on one %s attachment: %s", job.Kind, reason)
	}
	return err
}

// convert guarda el adjunto en un archivo privado, corre el comando con
// esa ruta como último argumento y devuelve su stdout. El archivo se
// borra siempre, también si el comando falla o vence el plazo.
func convert(ctx context.Context, argv []string, tmpDir, ext string, data []byte, timeout time.Duration) (string, error) {
	if len(argv) == 0 {
		return "", errors.New("no command configured")
	}
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return "", err
	}
	name := make([]byte, 12)
	if _, err := rand.Read(name); err != nil {
		return "", err
	}
	// El nombre lo generamos nosotros: nada del mensaje llega a la ruta.
	path := filepath.Join(tmpDir, "media-"+hex.EncodeToString(name)+ext)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", err
	}
	defer os.Remove(path)

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Sin shell: argv fijo más la ruta.
	cmd := exec.CommandContext(ctx, argv[0], append(append([]string{}, argv[1:]...), path)...)
	cmd.Dir = tmpDir
	cmd.Stdin = nil
	var out capped
	cmd.Stdout = &out
	cmd.Stderr = nil
	// Grupo propio: al vencer el plazo se termina el programa con todo lo
	// que haya lanzado (un script suele correr otro programa adentro).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("command failed: %w", err)
	}
	return out.buf.String(), nil
}

// capped junta hasta maxCmdOutput bytes y descarta el resto.
type capped struct{ buf bytes.Buffer }

func (c *capped) Write(p []byte) (int, error) {
	if room := maxCmdOutput - c.buf.Len(); room > 0 {
		if len(p) > room {
			c.buf.Write(p[:room])
		} else {
			c.buf.Write(p)
		}
	}
	return len(p), nil
}

// RunMedia convierte adjuntos pendientes a texto hasta que ctx termina.
// Los adjuntos solo viajan de WhatsApp a esta máquina: se guarda el
// texto y el archivo se borra.
func (c *Client) RunMedia(ctx context.Context, cfg MediaConfig) {
	cfg = cfg.withDefaults()
	if !cfg.Enabled() {
		return
	}
	sweepTmp(cfg.TmpDir)
	w := &mediaWorker{st: c.st, cfg: cfg, download: c.downloader(cfg), log: c.log, now: time.Now}
	for {
		did, err := w.step(ctx)
		if err != nil && ctx.Err() == nil {
			c.log.Warnf("attachment conversion: %v", err)
		}
		wait := cfg.Pause
		if !did || err != nil {
			wait = cfg.Idle
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// errTooBig: el adjunto real pesa más que el máximo, diga lo que diga el
// tamaño que declaró quien lo mandó.
var errTooBig = errors.New("attachment is larger than the limit")

// cappedFile es el archivo temporal donde se baja un adjunto. Corta la
// escritura al pasar el máximo: el tamaño que viene en el mensaje lo
// elige el remitente y no alcanza para confiar.
//
// El archivo va en un campo con nombre y no embebido a propósito: embebido,
// cappedFile heredaría ReadFrom de *os.File, io.Copy lo usaría y Write no
// se llamaría nunca.
type cappedFile struct {
	f    *os.File
	left int64 // bytes que todavía se pueden escribir con Write
	max  int64 // posición máxima para WriteAt
}

func newCappedFile(f *os.File, max int64) *cappedFile {
	return &cappedFile{f: f, left: max, max: max}
}

func (f *cappedFile) Write(p []byte) (int, error) {
	if int64(len(p)) > f.left {
		return 0, errTooBig
	}
	n, err := f.f.Write(p)
	f.left -= int64(n)
	return n, err
}

func (f *cappedFile) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 || off+int64(len(p)) > f.max {
		return 0, errTooBig
	}
	return f.f.WriteAt(p, off)
}

func (f *cappedFile) Read(p []byte) (int, error)              { return f.f.Read(p) }
func (f *cappedFile) ReadAt(p []byte, off int64) (int, error) { return f.f.ReadAt(p, off) }
func (f *cappedFile) Seek(off int64, whence int) (int64, error) {
	return f.f.Seek(off, whence)
}
func (f *cappedFile) Stat() (os.FileInfo, error) { return f.f.Stat() }
func (f *cappedFile) Truncate(size int64) error {
	if size > f.max {
		return errTooBig
	}
	return f.f.Truncate(size)
}

// downloader ata la descarga a los límites de la configuración.
func (c *Client) downloader(cfg MediaConfig) func(context.Context, store.MediaRef) ([]byte, error) {
	return func(ctx context.Context, ref store.MediaRef) ([]byte, error) {
		return c.downloadMedia(ctx, ref, cfg.MaxBytes, cfg.TmpDir)
	}
}

func (c *Client) downloadMedia(ctx context.Context, ref store.MediaRef, maxBytes uint64, tmpDir string) ([]byte, error) {
	if !c.Linked() || !c.cli.IsConnected() || !c.cli.IsLoggedIn() {
		return nil, errNotReady
	}
	var msg whatsmeow.DownloadableMessage
	switch ref.Kind {
	case "audio":
		msg = &waE2E.AudioMessage{
			DirectPath: proto.String(ref.DirectPath), MediaKey: ref.MediaKey, FileSHA256: ref.FileSHA256,
			FileEncSHA256: ref.FileEncSHA256, FileLength: proto.Uint64(ref.FileLength), Mimetype: proto.String(ref.Mimetype),
		}
	case "image":
		msg = &waE2E.ImageMessage{
			DirectPath: proto.String(ref.DirectPath), MediaKey: ref.MediaKey, FileSHA256: ref.FileSHA256,
			FileEncSHA256: ref.FileEncSHA256, FileLength: proto.Uint64(ref.FileLength), Mimetype: proto.String(ref.Mimetype),
		}
	default:
		return nil, fmt.Errorf("unsupported attachment kind %q", ref.Kind)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(tmpDir, "media-dl-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	// Margen para el relleno del cifrado y el código de autenticación.
	err = c.cli.DownloadToFile(ctx, msg, newCappedFile(tmp, int64(maxBytes)+1024))
	var data []byte
	if err == nil {
		if _, err = tmp.Seek(0, io.SeekStart); err == nil {
			data, err = io.ReadAll(io.LimitReader(tmp, int64(maxBytes)+1025))
		}
	}
	if errors.Is(err, errTooBig) {
		return nil, errTooBig
	}
	var httpErr whatsmeow.DownloadHTTPError
	if errors.As(err, &httpErr) && httpErr.Response != nil {
		switch httpErr.Response.StatusCode {
		case 403, 404, 410:
			return nil, errMediaGone
		}
	}
	return data, err
}

// mediaRef arma los datos de descarga de un mensaje, o nil si no tiene
// un adjunto que sepamos convertir.
func mediaRef(m *waE2E.Message) *store.MediaRef {
	switch {
	case m.GetAudioMessage() != nil:
		a := m.GetAudioMessage()
		return &store.MediaRef{Kind: "audio", DirectPath: a.GetDirectPath(), MediaKey: a.GetMediaKey(),
			FileSHA256: a.GetFileSHA256(), FileEncSHA256: a.GetFileEncSHA256(), FileLength: a.GetFileLength(),
			Mimetype: clipName(a.GetMimetype()), Seconds: a.GetSeconds()}
	case m.GetImageMessage() != nil:
		i := m.GetImageMessage()
		return &store.MediaRef{Kind: "image", DirectPath: i.GetDirectPath(), MediaKey: i.GetMediaKey(),
			FileSHA256: i.GetFileSHA256(), FileEncSHA256: i.GetFileEncSHA256(), FileLength: i.GetFileLength(),
			Mimetype: clipName(i.GetMimetype())}
	}
	return nil
}
