package wa

import (
	"strings"
	"unicode/utf8"

	"go.mau.fi/whatsmeow/proto/waE2E"
)

const (
	// maxTextBytes acota el texto guardado por mensaje: un contacto hostil
	// no puede inflar la base ni el contexto del modelo con un solo mensaje.
	maxTextBytes = 8000
	// maxNameRunes acota nombres de contactos y grupos.
	maxNameRunes = 100
	// maxIDBytes: los ids los elige quien envía.
	maxIDBytes = 128

	truncatedMark = " [...truncated]"
)

// clip corta s a lo sumo en max bytes sin partir un carácter.
func clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + truncatedMark
}

// clipName acota un nombre a maxNameRunes caracteres.
func clipName(s string) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= maxNameRunes {
		return s
	}
	return string([]rune(s)[:maxNameRunes])
}

// extract convierte un mensaje de WhatsApp en texto plano y un tipo.
// La media nunca se descarga: queda como un marcador entre corchetes más
// su epígrafe. ok=false significa que el mensaje no se guarda (reacciones,
// mensajes de protocolo, tipos no soportados).
func extract(m *waE2E.Message) (text, kind string, ok bool) {
	text, kind, ok = extractRaw(m)
	return clip(text, maxTextBytes), kind, ok
}

func extractRaw(m *waE2E.Message) (text, kind string, ok bool) {
	if m == nil {
		return "", "", false
	}
	join := func(tag, extra string) string {
		if extra = strings.TrimSpace(extra); extra != "" {
			return tag + " " + extra
		}
		return tag
	}
	switch {
	case m.GetConversation() != "":
		return m.GetConversation(), "text", true
	case m.GetExtendedTextMessage() != nil:
		t := m.GetExtendedTextMessage().GetText()
		return t, "text", t != ""
	case m.GetImageMessage() != nil:
		return join("[image]", m.GetImageMessage().GetCaption()), "image", true
	case m.GetVideoMessage() != nil:
		return join("[video]", m.GetVideoMessage().GetCaption()), "video", true
	case m.GetAudioMessage() != nil:
		if m.GetAudioMessage().GetPTT() {
			return "[voice note]", "audio", true
		}
		return "[audio]", "audio", true
	case m.GetDocumentMessage() != nil:
		d := m.GetDocumentMessage()
		return join(join("[document]", d.GetFileName()), d.GetCaption()), "document", true
	case m.GetStickerMessage() != nil:
		return "[sticker]", "other", true
	case m.GetLocationMessage() != nil:
		return join("[location]", m.GetLocationMessage().GetName()), "other", true
	case m.GetLiveLocationMessage() != nil:
		return "[live location]", "other", true
	case m.GetContactMessage() != nil:
		return join("[contact]", m.GetContactMessage().GetDisplayName()), "other", true
	case m.GetContactsArrayMessage() != nil:
		return "[contacts]", "other", true
	}
	for _, p := range []*waE2E.PollCreationMessage{
		m.GetPollCreationMessage(), m.GetPollCreationMessageV2(), m.GetPollCreationMessageV3(),
		m.GetPollCreationMessageV5(), m.GetPollCreationMessageV6(),
	} {
		if p != nil {
			return join("[poll]", p.GetName()), "other", true
		}
	}
	return "", "", false
}
