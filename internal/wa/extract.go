package wa

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/reflect/protoreflect"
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
	if text, ok := extractInteractive(m); ok {
		return text, "text", true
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

// expires informa si el mensaje es temporal según su propio contenido:
// WhatsApp lo marca con contextInfo.expiration en el mensaje, con o sin
// el envoltorio ephemeralMessage. Recorre el tipo que venga, para no
// depender de una lista de tipos conocidos.
func expires(m *waE2E.Message) bool {
	if m == nil {
		return false
	}
	found := false
	m.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if fd.Kind() != protoreflect.MessageKind || fd.IsList() || fd.IsMap() {
			return true
		}
		sub := v.Message()
		ci := sub.Descriptor().Fields().ByName("contextInfo")
		if ci == nil || ci.Kind() != protoreflect.MessageKind || ci.IsList() || !sub.Has(ci) {
			return true
		}
		info := sub.Get(ci).Message()
		exp := info.Descriptor().Fields().ByName("expiration")
		if exp != nil && exp.Kind() == protoreflect.Uint32Kind && info.Get(exp).Uint() > 0 {
			found = true
		}
		return !found
	})
	return found
}

// viewOnce informa si el adjunto viene marcado para ver una sola vez en
// el propio mensaje, sin el envoltorio viewOnceMessage.
func viewOnce(m *waE2E.Message) bool {
	return m.GetImageMessage().GetViewOnce() || m.GetVideoMessage().GetViewOnce() || m.GetAudioMessage().GetViewOnce()
}

// extractInteractive cubre los mensajes con botones y listas que mandan las
// cuentas de empresa, y las respuestas del usuario a esos botones. Devuelve
// el texto visible más las opciones como "[options] a | b".
func extractInteractive(m *waE2E.Message) (string, bool) {
	var parts, opts []string
	add := func(ss ...string) {
		for _, s := range ss {
			if s = strings.TrimSpace(s); s != "" {
				parts = append(parts, s)
			}
		}
	}
	opt := func(s string) {
		if s = strings.TrimSpace(s); s != "" {
			opts = append(opts, s)
		}
	}
	interactive := func(im *waE2E.InteractiveMessage) {
		add(im.GetHeader().GetTitle(), im.GetHeader().GetSubtitle(), im.GetBody().GetText(), im.GetFooter().GetText())
		for _, b := range im.GetNativeFlowMessage().GetButtons() {
			var p struct {
				DisplayText string `json:"display_text"`
				Title       string `json:"title"`
			}
			if json.Unmarshal([]byte(b.GetButtonParamsJSON()), &p) == nil {
				if p.DisplayText != "" {
					opt(p.DisplayText)
				} else {
					opt(p.Title)
				}
			}
		}
	}
	switch {
	case m.GetButtonsMessage() != nil:
		b := m.GetButtonsMessage()
		add(b.GetText(), b.GetContentText(), b.GetFooterText())
		for _, x := range b.GetButtons() {
			opt(x.GetButtonText().GetDisplayText())
		}
	case m.GetListMessage() != nil:
		l := m.GetListMessage()
		add(l.GetTitle(), l.GetDescription(), l.GetFooterText())
		for _, sec := range l.GetSections() {
			for _, r := range sec.GetRows() {
				opt(r.GetTitle())
			}
		}
	case m.GetTemplateMessage() != nil:
		t := m.GetTemplateMessage()
		h := t.GetHydratedTemplate()
		if h == nil {
			h = t.GetHydratedFourRowTemplate()
		}
		add(h.GetHydratedTitleText(), h.GetHydratedContentText(), h.GetHydratedFooterText())
		for _, b := range h.GetHydratedButtons() {
			opt(b.GetQuickReplyButton().GetDisplayText())
			opt(b.GetUrlButton().GetDisplayText())
			opt(b.GetCallButton().GetDisplayText())
		}
		if im := t.GetInteractiveMessageTemplate(); im != nil {
			interactive(im)
		}
	case m.GetInteractiveMessage() != nil:
		interactive(m.GetInteractiveMessage())
	case m.GetButtonsResponseMessage() != nil:
		add(m.GetButtonsResponseMessage().GetSelectedDisplayText())
	case m.GetTemplateButtonReplyMessage() != nil:
		add(m.GetTemplateButtonReplyMessage().GetSelectedDisplayText())
	case m.GetListResponseMessage() != nil:
		add(m.GetListResponseMessage().GetTitle())
	case m.GetInteractiveResponseMessage() != nil:
		add(m.GetInteractiveResponseMessage().GetBody().GetText())
	default:
		return "", false
	}
	if len(opts) > 0 {
		parts = append(parts, "[options] "+strings.Join(opts, " | "))
	}
	if len(parts) == 0 {
		return "", false
	}
	return strings.Join(parts, "\n"), true
}
