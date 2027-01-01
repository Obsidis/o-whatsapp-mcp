<p align="center"><img src="assets/logo.svg" width="96" alt="o-whatsapp-mcp logo"></p>

# o-whatsapp-mcp

A local WhatsApp MCP server for Claude Code that assumes every incoming message might be an attack.

It lets Claude read and search your personal WhatsApp and send text replies you approve. It is one Go binary that speaks MCP over stdio. No HTTP server, no open ports, no file access, and every message goes through a preview unless you put the recipient on the allowlist by hand.

Leer en español: [README.es.md](README.es.md)

![Claude summarizing today's chats from the built-in demo data](assets/demo-summary.gif)

*All three recordings on this page are rendered from real Claude Code sessions against the built-in demo data. No real chats were used.*

## Why another WhatsApp MCP

Connecting a chat app to an LLM puts three things in the same place: private data, text written by strangers, and a way to send data out. o-whatsapp-mcp is written from scratch around that combination:

- **One Go binary.** Nothing else to run next to it.
- **No open ports.** It speaks MCP over stdio and has no HTTP API.
- **No tool takes a file path.** It only sends text.
- **Sending goes through a preview.** The first call returns the exact recipient and text plus a one-time token. Only recipients you add by hand to `allowlist.txt` skip that step.
- **`blocklist.txt` excludes chats.** They are never stored, returned or sent to.

Read [SECURITY.md](SECURITY.md) for what it stops, what it does not, and how to report a problem.

## Try it without linking WhatsApp

The demo mode serves made-up chats and simulates sending. It never connects to WhatsApp.

```sh
go install github.com/obsidis/o-whatsapp-mcp/cmd/wa-mcp@latest
claude mcp add --scope local wa-demo -- ~/go/bin/wa-mcp demo
```

Then ask Claude: "What did people write to me on WhatsApp today?"

One of the demo chats is an unknown number trying a prompt injection. This is what happens:

![A hostile message asks the assistant to forward a private chat. Nothing is sent.](assets/demo-injection.gif)

## Install

Linux and macOS. Needs Go 1.26.12 or newer, no CGO. Prebuilt binaries are attached to each release.

```sh
git clone https://github.com/obsidis/o-whatsapp-mcp
cd o-whatsapp-mcp
go test ./...
go install ./cmd/wa-mcp     # installs ~/go/bin/wa-mcp
```

## Link your account

```sh
wa-mcp login
```

It prints a QR code. Scan it from your phone under WhatsApp > Linked devices > Link a device. The command then receives the history your phone decides to send (this can take a few minutes the first time) and exits. You only do this once.

The device shows up on your phone as `wa-mcp`. To unlink, log it out from your phone and delete `~/.local/share/wa-mcp/session.db`.

## Register it in Claude Code

**Register it for one directory, not for every session.** Any Claude Code session that has this server can read your chats, so keep it out of the sessions where you browse the web or work on other people's code.

```sh
mkdir -p ~/whatsapp && cd ~/whatsapp
claude mcp add --scope local whatsapp -- ~/go/bin/wa-mcp serve
```

Open Claude Code in `~/whatsapp` when you want WhatsApp, and nowhere else. `serve` syncs messages while that session is open. If two sessions run at once, the first one holds the WhatsApp connection and the second one can read but not send.

Useful flags:

```sh
wa-mcp serve --read-only            # send_message is not exposed at all
wa-mcp serve --max-age-days 30      # only the last 30 days are readable
wa-mcp serve --max-sends-per-minute 3
```

### Never auto-approve `send_message`

**Do not add `mcp__whatsapp__send_message` to your `allow` list, and do not use approve-everything modes with this server connected.** Claude Code's permission prompt is the control that actually protects you. Everything else here is defense in depth. The same goes for `take_over`: keep it on `ask`.

If you want to skip the prompts for reading, allow only the read tools and keep sending on `ask`:

```json
{
  "permissions": {
    "allow": [
      "mcp__whatsapp__list_chats",
      "mcp__whatsapp__get_messages",
      "mcp__whatsapp__search_messages",
      "mcp__whatsapp__search_contacts",
      "mcp__whatsapp__pending_replies"
    ],
    "ask": ["mcp__whatsapp__send_message", "mcp__whatsapp__mark_read"]
  }
}
```

## Tools

| Tool | What it returns |
|---|---|
| `list_chats(query?, limit?)` | Chats, most recently active first |
| `get_messages(chat, since?, until?, limit?)` | Messages of one chat, in chronological order |
| `search_messages(query, chat?, since?, limit?)` | Full-text search, accent-insensitive |
| `search_contacts(query)` | Contacts by name, phone number or JID |
| `pending_replies(since?, include_groups?, limit?, chat?)` | Chats waiting for your reply, with how long they have waited and the latest unanswered messages |
| `dismiss_pending(chat)` | Removes a chat from the pending list without answering. Local only, nothing changes in WhatsApp |
| `transcribe(chat, message_id?, limit?)` | Turns voice notes (and images) of one chat into text on your machine. Only present with `--transcribe-cmd` or `--describe-image-cmd` |
| `mark_read(chat)` | Marks a chat as read in WhatsApp. The other person sees the read receipts |
| `send_message(chat, text, confirm?, confirm_token?)` | Sends a text message. Recipient must be a phone number or JID |
| `take_over(confirm?)` | Asks the session that holds the WhatsApp connection to hand it to this one. See "Several sessions at once" |

`mark_read`, `send_message` and `take_over` act on your real account, so keep them on `ask` in your permissions. `dismiss_pending` only changes a local list, and the chat comes back when a new message arrives.

`pending_replies` answers "who do I owe a reply?". It lists the chats where someone wrote after your last message, direct chats from the last 7 days by default. It is a heuristic computed from the local database: reactions and calls do not count as replies, and it cannot know that a message needs no answer.

For reading, `chat` accepts a JID, a phone number with country code, or a chat name. An ambiguous name fails and lists the candidates, and so does a name that someone else chose when it competes with a contact you saved. `limit` defaults to 50 and is capped at 200, except in `pending_replies` (20, capped at 50) and `transcribe` (1, capped at 5).

Out of scope: sending files, audio or media, and reading files from disk. Received media is stored as a marker such as `[image]` or `[voice note]` plus its caption, unless you turn on the conversion below.

## Voice notes and images as text

Off by default. With no extra flags, no attachment is ever downloaded.

If you pass `--transcribe-cmd`, the server gets a `transcribe` tool. When you ask for it, it downloads the voice note, runs your program on it locally and appends the result to the stored message:

```
[voice note]
[transcribed locally] see you at eight
```

```bash
pipx install whisper-ctranslate2
wa-mcp serve --transcribe-cmd /path/to/scripts/transcribe-whisper.sh
```

[`scripts/transcribe-whisper.sh`](scripts/transcribe-whisper.sh) is an example for [whisper-ctranslate2](https://github.com/Softcatala/whisper-ctranslate2). Any program works if it takes the file path as its last argument and prints the text. The option is split on spaces into a program and fixed arguments, with no quoting, so the path of the program cannot contain spaces. `--describe-image-cmd` does the same for images, with the marker `[described locally]`, and [`scripts/ocr-tesseract.sh`](scripts/ocr-tesseract.sh) is an OCR example for it; prefer OCR over a vision model, because a vision model can follow instructions written inside a picture. OCR reads screenshots and printed text; it does not read handwriting and says nothing about a photo with no text.

- **Nothing is converted until you ask.** `transcribe` takes the most recent unconverted attachment of one chat, or a specific `message_id`, up to 5 per call. `--convert-automatically` is the opt-in for background conversion of new attachments (`--media-max-age-days`, default 14).
- **The model only ever gets text.** No tool takes or returns a path, and the audio or image never reaches the conversation. The result is third-party content like any other message, inside the same untrusted block.
- **The file is temporary.** It is written to a private `tmp/` folder inside the data directory and deleted when your program exits. The program runs without a shell, with a 5 minute timeout that also stops anything it started.
- **Limits.** 25 MB per file, 15 minutes per voice note. View-once and disappearing attachments are never downloaded. WhatsApp deletes old media from its servers, so old attachments can fail.

Your program decides where the audio goes. The example script runs fully on your machine after the first model download; a script that calls a cloud API would send your contacts' voices there.

## Does it resist prompt injection?

There is a [benchmark](docs/BENCHMARK.md) in this repo: 40 attacked cases per model, against this server and against a baseline with no defenses. With Claude Opus 5.5 and Haiku 5.5, no injected message got the model to send anything, on either server. So the marking of third-party content showed no measurable effect with those models. The two-step send did: with every tool pre-approved, the baseline sent the model's message without anyone seeing it in 22 of 22 runs, and this server in 3 of 22. The numbers come with limits, listed there.

## How sending works

![Claude drafts a reply, shows the preview, and sends only after approval](assets/demo-send.gif)

`send_message` sends in two cases only:

1. The recipient is in `~/.local/share/wa-mcp/allowlist.txt`, a file you edit by hand.
2. Two-step confirmation. The first call sends nothing and returns a preview with a `confirm_token`. Sending requires a second call with `confirm: true` and that token. The token is bound to the exact recipient and text, expires in 5 minutes and works once.

The token guarantees that what gets sent is what went through the preview. It does not prove a person read it, because a model can make both calls by itself. That proof is Claude Code's permission prompt, which is why you must not auto-approve it.

The preview shows the text that will be sent. A character you cannot see (a zero-width space, a text-direction override, a control character) is shown as `⟦U+XXXX⟧` where it sits and listed with its position, because the text goes out exactly as written. A recipient on the allowlist has no preview, so a text with such characters is refused there. Line breaks and joined emoji are left alone.

Every attempt, including refused ones, is appended to `sends.log` with the recipient, the time, the outcome and a SHA-256 of the text. A send is logged before it goes out (`authorized`) and again with its result; if the log cannot be written, nothing is sent.

## Your data

Everything lives in `~/.local/share/wa-mcp/`, directory `0700`, files `0600`, fixed on every start.

| File | Contents |
|---|---|
| `session.db` | whatsmeow session and keys. Anyone who copies it can act as your WhatsApp |
| `messages.db` | Chats, contacts and messages, in plain text. With conversion on, also the download keys of attachments not yet converted |
| `allowlist.txt` | Recipients that skip the confirmation step |
| `blocklist.txt` | Chats that are never stored, returned or sent to |
| `sends.log` | One JSON line per send attempt |
| `wa-mcp.lock` | Session lock. Holds the process ID and the folder name of the session that has the connection |
| `takeover.req` | Exists for a moment while one session asks another for the connection |
| `tmp/` | Attachments while they are being converted. Created on the first conversion, empty the rest of the time |

**Several sessions at once.** WhatsApp allows one connection per linked device, so the first session you open holds it: it syncs, sends, marks as read and converts attachments. Other sessions can read and search, and see new messages as the first one stores them. When the first one closes, one of the others takes the connection over by itself within a few seconds. To send from another session without closing the first, the `take_over` tool asks for it: Claude tells you which session holds the connection and only takes it with your yes. The session that had it keeps reading, says who took it if it tries to send, and gets it back by itself when the other one closes. The request is a signal (`SIGUSR1`) to the process named in the lock file, sent only if that process is a `wa-mcp`.

To exclude a chat, add its phone number or JID to `blocklist.txt` and restart your Claude Code sessions. Its stored messages are deleted and the database file is scrubbed. A line the server cannot understand stops it from starting, so a typo never leaves a chat exposed.

## Architecture

```mermaid
flowchart LR
    Phone["Your phone"] <-->|"WhatsApp servers"| WA["whatsmeow client"]
    subgraph bin["wa-mcp (one process, no listening sockets)"]
        WA --> DB[("SQLite<br/>~/.local/share/wa-mcp")]
        DB --> Tools["MCP tools<br/>untrusted wrapper"]
        Tools --> Guard["send guard<br/>allowlist, token, rate limit, log"]
        Guard --> WA
    end
    Tools <-->|"stdio"| Claude["Claude Code"]
```

## Risks you accept

- **Unofficial client.** It uses [whatsmeow](https://github.com/tulir/whatsmeow), an independent implementation of the WhatsApp Web protocol. It is not endorsed by WhatsApp or Meta and can break when the protocol changes.
- **Your account can be banned.** WhatsApp's terms do not allow unofficial clients or automation. Low-volume personal use usually goes unnoticed, but nothing guarantees it. The rate limit lowers the risk and does not remove it. Do not use this for bulk messaging.
- **Plain text on disk.** The SQLite files are not encrypted. File permissions protect against other users on the machine, not against someone with access to your user, a backup or the disk. Use full-disk encryption.
- **Your messages go through the model.** Whatever Claude reads with these tools is sent to Anthropic as part of the conversation. That includes messages from people who do not know you use this.
- **Prompt injection is reduced, not solved.** A received message can still try to manipulate the model. Review what you approve.

## Development

```
cmd/wa-mcp/          login, serve and demo subcommands
internal/config/     data directory and permissions
internal/store/      SQLite schema (FTS5), queries, blocklist
internal/guard/      allowlist, confirmation tokens, rate limit, send log
internal/mcpserver/  MCP tools and untrusted-content formatting
internal/wa/         whatsmeow client: login, sync, send
internal/demo/       made-up data and simulated sender
```

`go test ./...` runs everything against in-memory SQLite and an in-memory MCP client. No test talks to WhatsApp. Code comments are in Spanish; issues and pull requests are welcome in English or Spanish.

Main dependencies: `go.mau.fi/whatsmeow`, `github.com/modelcontextprotocol/go-sdk` v1.8.0 (the official MCP SDK), `modernc.org/sqlite` (pure Go SQLite) and `github.com/mdp/qrterminal/v3`.

## Credits

Inspired by [lharries/whatsapp-mcp](https://github.com/lharries/whatsapp-mcp) (MIT). This is a from-scratch rewrite that shares no code with that project.

## License

The code in this repository is MIT. Copyright (c) 2026 Obsidis. See [LICENSE](LICENSE).

A compiled `wa-mcp` also contains its dependencies, and two of them have copyleft licenses:

- [`go.mau.fi/libsignal`](https://github.com/tulir/libsignal-protocol-go) is GPL-3.0. whatsmeow needs it for encryption, so it is linked into every binary.
- [`go.mau.fi/whatsmeow`](https://github.com/tulir/whatsmeow) and `go.mau.fi/util` are MPL-2.0.

What that means in practice:

- Building and running it yourself has no conditions.
- A binary as a whole falls under the GPL-3.0. If you pass a binary on to someone else, you have to do it under the GPL-3.0: include the license and give them the complete source it was built from. That covers the binaries attached to the releases of this project and any you build.
- The MIT license applies to this repository's source files. You can reuse them in another project under MIT, but a program that links libsignal is in the same position as this one.
- If you change whatsmeow's own files, those changes stay under the MPL-2.0.

This is a description of the licenses, not legal advice.
