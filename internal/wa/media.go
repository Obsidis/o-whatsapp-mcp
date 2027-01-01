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

// MediaConfig controls the local conversion of attachments to text. An
// empty command leaves that attachment kind not downloaded or converted.
//
// Each command is a local program that receives the file path as its
// last argument and writes the text to stdout. Whoever starts the
// server chooses it, on the command line; no MCP tool can change it or
// pass it paths.
type MediaConfig struct {
	AudioCmd []string // voice notes and audio -> transcription
	ImageCmd []string // images -> description or recognized text

	TmpDir          string        // private folder for the file while it is converted
	MaxAge          time.Duration // attachments of older messages are not downloaded
	MaxBytes        uint64        // maximum attachment size
	MaxAudioSeconds uint32        // maximum audio duration
	Timeout         time.Duration // maximum command time per attachment
	MaxAttempts     int           // attempts before giving it up as failed
	Pause           time.Duration // wait between attachments: no burst downloads
	Idle            time.Duration // wait when nothing is pending
}

// Enabled reports whether there is any attachment kind to convert.
func (c MediaConfig) Enabled() bool { return len(c.AudioCmd) > 0 || len(c.ImageCmd) > 0 }

// Kinds returns the attachment kinds that have a command configured.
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
	// maxCmdOutput caps what is read from the command.
	maxCmdOutput = 64 << 10
	// The download data comes from the sender: it is validated before being stored.
	maxDirectPath = 1024
	mediaKeyLen   = 32

	audioMarker = "[transcribed locally]"
	imageMarker = "[described locally]"
)

// errMediaGone: the attachment is no longer on WhatsApp's servers.
var errMediaGone = errors.New("media is no longer available on WhatsApp's servers")

// errNotReady: not connected right now; it does not count as an attempt.
var errNotReady = errors.New("not connected")

type mediaWorker struct {
	st       *store.Store
	cfg      MediaConfig
	download func(ctx context.Context, ref store.MediaRef) ([]byte, error)
	log      waLog.Logger
	now      func() time.Time
}

func (w *mediaWorker) kinds() []string { return w.cfg.Kinds() }

// Outcomes of processing an attachment.
const (
	OutcomeConverted = "converted"
	OutcomeTooLarge  = "skipped: too large"
	OutcomeTooLong   = "skipped: too long"
	OutcomeExpired   = "skipped: no longer available on WhatsApp's servers"
	OutcomeDownload  = "failed: download"
	OutcomeConvert   = "failed: local conversion"
	OutcomeOffline   = "not connected to WhatsApp"
)

// step processes at most one attachment. did=false: nothing was pending
// or there is no connection.
func (w *mediaWorker) step(ctx context.Context) (did bool, err error) {
	job, err := w.st.NextMedia(ctx, w.kinds(), w.now().Add(-w.cfg.MaxAge))
	if err != nil || job == nil {
		return false, err
	}
	outcome, err := w.process(ctx, job)
	return outcome != OutcomeOffline, err
}

// process downloads an attachment, converts it to text and stores the result.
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

// MediaConverter converts attachments to text only when asked.
type MediaConverter struct {
	c   *Client
	cfg MediaConfig
}

// NewMediaConverter returns nil if no command is configured.
func (c *Client) NewMediaConverter(cfg MediaConfig) *MediaConverter {
	if !cfg.Enabled() {
		return nil
	}
	cfg = cfg.withDefaults()
	sweepTmp(cfg.TmpDir)
	return &MediaConverter{c: c, cfg: cfg}
}

// sweepTmp deletes the attachments left behind by an interrupted run.
// Only the instance with the connection converts, so nobody else uses them.
func sweepTmp(dir string) {
	if dir == "" {
		return
	}
	old, _ := filepath.Glob(filepath.Join(dir, "media-*"))
	for _, f := range old {
		os.RemoveAll(f)
	}
	// The Whisper example script leaves its folder next to the audio.
	old, _ = filepath.Glob(filepath.Join(dir, "whisper.*"))
	for _, f := range old {
		os.RemoveAll(f)
	}
}

// ConvertChat converts, on demand, the most recent pending attachments
// of a chat (or a specific one if messageID is not empty). It does the
// work right away and returns what happened with each one.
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

// fail records the attempt. The reason is always a fixed text: neither
// the command output nor the attachment content reaches the database or
// the log.
func (w *mediaWorker) fail(ctx context.Context, job *store.MediaJob, reason string) error {
	final, err := w.st.FailMedia(ctx, job.ChatJID, job.ID, reason, w.cfg.MaxAttempts)
	if final {
		w.log.Warnf("gave up on one %s attachment: %s", job.Kind, reason)
	}
	return err
}

// convert saves the attachment to a private file, runs the command with
// that path as its last argument and returns its stdout. The file is
// always deleted, also if the command fails or the deadline passes.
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
	// We generate the name ourselves: nothing from the message reaches the path.
	path := filepath.Join(tmpDir, "media-"+hex.EncodeToString(name)+ext)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", err
	}
	defer os.Remove(path)

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// No shell: fixed argv plus the path.
	cmd := exec.CommandContext(ctx, argv[0], append(append([]string{}, argv[1:]...), path)...)
	cmd.Dir = tmpDir
	cmd.Stdin = nil
	var out capped
	cmd.Stdout = &out
	cmd.Stderr = nil
	// Own group: when the deadline passes, the program is killed along with
	// everything it started (a script usually runs another program inside).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("command failed: %w", err)
	}
	return out.buf.String(), nil
}

// capped collects up to maxCmdOutput bytes and discards the rest.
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

// RunMedia converts pending attachments to text until ctx ends.
// Attachments only travel from WhatsApp to this machine: the text is
// stored and the file is deleted.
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

// errTooBig: the actual attachment is larger than the maximum, whatever
// size the sender declared.
var errTooBig = errors.New("attachment is larger than the limit")

// cappedFile is the temporary file an attachment is downloaded to. It
// stops writing past the maximum: the size in the message is chosen by
// the sender and is not enough to trust.
//
// The file is in a named field and not embedded on purpose: embedded,
// cappedFile would inherit ReadFrom from *os.File, io.Copy would use it
// and Write would never be called.
type cappedFile struct {
	f    *os.File
	left int64 // bytes that can still be written with Write
	max  int64 // maximum position for WriteAt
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

// downloader ties the download to the limits in the configuration.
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
	// Margin for the encryption padding and the authentication code.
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

// mediaRef builds the download data of a message, or nil if it has no
// attachment we know how to convert.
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
