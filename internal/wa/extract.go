package wa

import (
	"strings"

	"go.mau.fi/whatsmeow/proto/waE2E"
)

// extract convierte un mensaje de WhatsApp en texto plano y un tipo.
// La media nunca se descarga: queda como un marcador entre corchetes más
// su epígrafe. ok=false significa que el mensaje no se guarda (reacciones,
// mensajes de protocolo, tipos no soportados).
func extract(m *waE2E.Message) (text, kind string, ok bool) {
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
		return join("[imagen]", m.GetImageMessage().GetCaption()), "image", true
	case m.GetVideoMessage() != nil:
		return join("[video]", m.GetVideoMessage().GetCaption()), "video", true
	case m.GetAudioMessage() != nil:
		if m.GetAudioMessage().GetPTT() {
			return "[nota de voz]", "audio", true
		}
		return "[audio]", "audio", true
	case m.GetDocumentMessage() != nil:
		d := m.GetDocumentMessage()
		return join(join("[documento]", d.GetFileName()), d.GetCaption()), "document", true
	case m.GetStickerMessage() != nil:
		return "[sticker]", "other", true
	case m.GetLocationMessage() != nil:
		return join("[ubicación]", m.GetLocationMessage().GetName()), "other", true
	case m.GetLiveLocationMessage() != nil:
		return "[ubicación en vivo]", "other", true
	case m.GetContactMessage() != nil:
		return join("[contacto]", m.GetContactMessage().GetDisplayName()), "other", true
	case m.GetContactsArrayMessage() != nil:
		return "[contactos]", "other", true
	}
	for _, p := range []*waE2E.PollCreationMessage{
		m.GetPollCreationMessage(), m.GetPollCreationMessageV2(), m.GetPollCreationMessageV3(),
		m.GetPollCreationMessageV5(), m.GetPollCreationMessageV6(),
	} {
		if p != nil {
			return join("[encuesta]", p.GetName()), "other", true
		}
	}
	return "", "", false
}
