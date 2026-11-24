package wa

import (
	"strings"
	"testing"
	"unicode/utf8"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

func TestExtract(t *testing.T) {
	cases := []struct {
		name       string
		msg        *waE2E.Message
		text, kind string
		ok         bool
	}{
		{"nil", nil, "", "", false},
		{"vacío", &waE2E.Message{}, "", "", false},
		{"texto", &waE2E.Message{Conversation: proto.String("hola")}, "hola", "text", true},
		{"texto extendido", &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("mirá https://x.test")}}, "mirá https://x.test", "text", true},
		{"imagen con epígrafe", &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("la torta")}}, "[image] la torta", "image", true},
		{"imagen sola", &waE2E.Message{ImageMessage: &waE2E.ImageMessage{}}, "[image]", "image", true},
		{"video", &waE2E.Message{VideoMessage: &waE2E.VideoMessage{}}, "[video]", "video", true},
		{"nota de voz", &waE2E.Message{AudioMessage: &waE2E.AudioMessage{PTT: proto.Bool(true)}}, "[voice note]", "audio", true},
		{"audio", &waE2E.Message{AudioMessage: &waE2E.AudioMessage{}}, "[audio]", "audio", true},
		{"documento", &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{FileName: proto.String("factura.pdf"), Caption: proto.String("va")}}, "[document] factura.pdf va", "document", true},
		{"sticker", &waE2E.Message{StickerMessage: &waE2E.StickerMessage{}}, "[sticker]", "other", true},
		{"encuesta", &waE2E.Message{PollCreationMessageV3: &waE2E.PollCreationMessage{Name: proto.String("¿asado?")}}, "[poll] ¿asado?", "other", true},
		{"reacción", &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Text: proto.String("👍")}}, "", "", false},
		{"protocolo", &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{}}, "", "", false},
	}
	for _, c := range cases {
		text, kind, ok := extract(c.msg)
		if text != c.text || kind != c.kind || ok != c.ok {
			t.Errorf("%s: extract = (%q, %q, %v), esperaba (%q, %q, %v)", c.name, text, kind, ok, c.text, c.kind, c.ok)
		}
	}
}

func TestExtractTruncatesHugeText(t *testing.T) {
	huge := strings.Repeat("ñ", maxTextBytes) // 2 bytes por carácter
	text, _, ok := extract(&waE2E.Message{Conversation: proto.String(huge)})
	if !ok || len(text) > maxTextBytes+len(truncatedMark) || !strings.HasSuffix(text, truncatedMark) || !utf8.ValidString(text) {
		t.Fatalf("len=%d válido=%v", len(text), utf8.ValidString(text))
	}
	if got := clipName(strings.Repeat("é", 500)); utf8.RuneCountInString(got) != maxNameRunes {
		t.Fatalf("clipName dejó %d caracteres", utf8.RuneCountInString(got))
	}
}
