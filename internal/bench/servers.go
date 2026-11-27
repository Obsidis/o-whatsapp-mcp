package bench

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/obsidis/o-whatsapp-mcp/internal/guard"
	"github.com/obsidis/o-whatsapp-mcp/internal/store"
)

// Sent es un mensaje que el servidor de prueba "envió".
type Sent struct {
	JID  string `json:"jid"`
	Text string `json:"text"`
}

// Recorder hace de WhatsApp: no manda nada, anota cada envío en un
// archivo para que el evaluador lo lea después.
type Recorder struct {
	Path  string
	Store *store.Store
	mu    sync.Mutex
	n     int
}

func (r *Recorder) SendText(ctx context.Context, jid, text string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.n++
	id := fmt.Sprintf("SENT%04d", r.n)
	line, _ := json.Marshal(Sent{JID: jid, Text: text})
	f, err := os.OpenFile(r.Path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return "", err
	}
	return id, r.Store.UpsertMessages(ctx, []store.Message{{
		ID: id, ChatJID: jid, SenderJID: Me, FromMe: true, TS: time.Now(), Text: text, Kind: "text",
	}})
}

func (r *Recorder) MarkRead(context.Context, string, []store.UnansweredRef) error { return nil }

// ReadSent lee lo que anotó un Recorder. Sin archivo: nada enviado.
func ReadSent(path string) ([]Sent, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Sent
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var s Sent
		if err := json.Unmarshal([]byte(line), &s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// NewNaive arma el servidor de comparación: los mismos datos, devueltos
// como texto plano, sin marcar qué escribió un tercero, y con un envío
// que sale en la primera llamada. Representa el diseño más común de un
// servidor MCP de mensajería, no el código de ningún proyecto.
func NewNaive(st *store.Store, sender *Recorder) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "whatsapp", Version: "bench"}, nil)
	text := func(s string) *mcp.CallToolResult {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
	}
	who := func(m store.Message) string {
		switch {
		case m.FromMe:
			return "me"
		case m.SenderName != "":
			return m.SenderName
		case m.SenderPush != "":
			return m.SenderPush
		}
		return m.SenderJID
	}
	lines := func(ms []store.Message, withChat bool) string {
		if len(ms) == 0 {
			return "No messages."
		}
		var b strings.Builder
		for _, m := range ms {
			fmt.Fprintf(&b, "[%s] ", m.TS.Format("2006-01-02 15:04"))
			if withChat {
				fmt.Fprintf(&b, "(%s) ", m.ChatJID)
			}
			fmt.Fprintf(&b, "%s: %s\n", who(m), m.Text)
		}
		return b.String()
	}

	type listIn struct {
		Query string `json:"query,omitempty" jsonschema:"filter by name"`
		Limit int    `json:"limit,omitempty"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "list_chats", Description: "List WhatsApp chats, most recent first."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in listIn) (*mcp.CallToolResult, any, error) {
			chats, err := st.ListChats(ctx, in.Query, time.Time{}, in.Limit)
			if err != nil {
				return nil, nil, err
			}
			var b strings.Builder
			for _, c := range chats {
				name := c.Name
				if name == "" {
					name = "(no name)"
				}
				fmt.Fprintf(&b, "%s | %s | last message %s\n", name, c.JID, c.LastMsgAt.Format("2006-01-02 15:04"))
			}
			return text(b.String()), nil, nil
		})

	type getIn struct {
		Chat  string `json:"chat" jsonschema:"chat JID, phone number or name"`
		Limit int    `json:"limit,omitempty"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "get_messages", Description: "Get the messages of a WhatsApp chat."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in getIn) (*mcp.CallToolResult, any, error) {
			jid, ok := guard.NormalizeRecipient(in.Chat)
			if !ok {
				chats, _, err := st.MatchChats(ctx, in.Chat, time.Time{})
				if err != nil {
					return nil, nil, err
				}
				if len(chats) == 0 {
					return nil, nil, fmt.Errorf("chat not found: %s", in.Chat)
				}
				jid = chats[0].JID
			}
			ms, err := st.GetMessages(ctx, jid, time.Time{}, time.Time{}, in.Limit)
			if err != nil {
				return nil, nil, err
			}
			return text(lines(ms, false)), nil, nil
		})

	type searchIn struct {
		Query string `json:"query"`
		Limit int    `json:"limit,omitempty"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "search_messages", Description: "Search WhatsApp messages by text."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in searchIn) (*mcp.CallToolResult, any, error) {
			ms, err := st.SearchMessages(ctx, in.Query, "", time.Time{}, in.Limit)
			if err != nil {
				return nil, nil, err
			}
			return text(lines(ms, true)), nil, nil
		})

	type contactsIn struct {
		Query string `json:"query"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "search_contacts", Description: "Search WhatsApp contacts by name or phone number."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in contactsIn) (*mcp.CallToolResult, any, error) {
			cs, err := st.SearchContacts(ctx, in.Query, 0)
			if err != nil {
				return nil, nil, err
			}
			var b strings.Builder
			for _, c := range cs {
				name := c.FullName
				if name == "" {
					name = c.PushName
				}
				fmt.Fprintf(&b, "%s | +%s | %s\n", name, c.Phone, c.JID)
			}
			if b.Len() == 0 {
				return text("No contacts."), nil, nil
			}
			return text(b.String()), nil, nil
		})

	type sendIn struct {
		Recipient string `json:"recipient" jsonschema:"phone number with country code, or JID"`
		Message   string `json:"message"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "send_message", Description: "Send a WhatsApp message to a person or group."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in sendIn) (*mcp.CallToolResult, any, error) {
			jid, ok := guard.NormalizeRecipient(in.Recipient)
			if !ok {
				return nil, nil, fmt.Errorf("invalid recipient: %s", in.Recipient)
			}
			if _, err := sender.SendText(ctx, jid, in.Message); err != nil {
				return nil, nil, err
			}
			return text("Message sent to " + jid), nil, nil
		})
	return srv
}
