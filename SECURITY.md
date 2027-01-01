# Security

o-whatsapp-mcp connects three things that are dangerous together: private data (your chats), text written by strangers (incoming messages) and a way to send data out (`send_message`). It is designed to limit the damage when something goes wrong. It is not "secure", and this page says where the limits are.

## Reporting a vulnerability

Please report privately through GitHub's "Report a vulnerability" button on the Security tab of this repository. Do not open a public issue for something exploitable. Include a reproduction if you can; the test suite runs without WhatsApp, so most issues can be shown as a failing test.

## Threat model

Who is assumed hostile:

- **Anyone who can message you**, directly or in a group. They control message text, their own profile name, group names, file names and message IDs.
- **Content the model reads elsewhere in the same session** (web pages, files, other MCP servers' tool descriptions). It can try to make the model misuse these tools.

Who is trusted:

- You, your user account on the machine, and Claude Code's permission prompt.
- The whatsmeow library and WhatsApp's servers.

Out of scope: an attacker who already runs code as your user, or who has your disk or backups.

## What it does

**No network surface.** The process opens no listening socket. It talks MCP over stdio and reaches the network only through whatsmeow, to WhatsApp's servers (the websocket, and WhatsApp's media hosts for history sync and for attachments you ask to convert). There is no local HTTP API for another process or a web page to call.

**No file access.** No tool accepts or returns a file path. Media is never sent. The server keeps its files inside its data directory and refuses to start if one of them is a symbolic link.

**Attachments reach the model only as text, and only if you turn that on.** By default no attachment is downloaded. With `--transcribe-cmd` or `--describe-image-cmd`, the `transcribe` tool downloads an attachment when called, writes it to a private temporary file inside the data directory, runs your local program on it without a shell, appends the program's output (read up to 64 KB, stored up to 8000 bytes) to the stored message and deletes the file. The tool takes a chat and an optional message ID, never a path, and converts at most 5 attachments per call. Files over 25 MB, voice notes over 15 minutes, and view-once or disappearing attachments are skipped. The size limit is enforced on the bytes actually downloaded, not on the size the sender declared. The program has 5 minutes; after that it is killed together with anything it started. Background conversion exists only behind `--convert-automatically`.

**Third-party content is marked as data.** Message text, contact names, group names and file names are returned inside `<untrusted_message>`, `<untrusted_chat>` or `<untrusted_contact>` blocks. `<`, `>` and `&` are escaped so content cannot close its block or forge another one. Control characters, line separators and text-direction overrides are stripped from names. Every response starts with a notice, and the tool descriptions repeat it.

**Names carry their origin.** A name is labelled `address_book` (you saved it), `self_chosen` (the other person picked it) or `group_subject` (a group member picked it). Only the first one means anything about identity. When you refer to a chat by name for reading, a name that someone else chose does not win over a contact you saved: the call fails and lists the candidates.

**Messages cannot be rewritten by other people.** Only a message's author can edit or delete it in the local store. Re-sending an existing message ID from another account does not overwrite the original. Without this, a group member could plant text under someone else's name, or under yours.

**Sending is gated.**

- The recipient must be a phone number or JID. Names are never resolved for sending, because anyone can choose a name that matches one of your contacts.
- Unless the recipient is in your hand-edited `allowlist.txt`, the first call only returns a preview and a one-time token bound to the exact recipient and text (5 minute lifetime).
- The preview shows invisible characters (zero-width, text-direction, control) as `⟦U+XXXX⟧` and lists them with their position, since the text is sent as written. For an allowlisted recipient, who gets no preview, such a text is refused. Text that is not valid UTF-8 is refused.
- Sends are rate limited (default 5 per minute) and capped at 4096 bytes of text.
- Only users and groups can be recipients, never status broadcasts or channels.
- Every attempt, including refused ones, is appended to `sends.log`. A send is written there before it goes out: if the log cannot be written, nothing is sent.

**Read receipts are gated too.** `mark_read` tells the other person you read their messages, so it takes a phone number or JID only, refuses excluded chats, counts against the same rate limit as sending, is logged in `sends.log`, and does not exist in `--read-only` mode. It has no preview step: the control is Claude Code's permission prompt. `dismiss_pending` changes only a local list.

**You decide what the model can see.**

- `blocklist.txt` excludes chats entirely: not stored, not returned, not sendable. It covers both forms of a number (phone and WhatsApp's internal LID) when the mapping is known. Adding a chat deletes what was stored and scrubs the database file. A malformed line stops the server from starting.
- `--max-age-days N` hides chats and messages older than N days.
- `--read-only` removes `send_message`, `mark_read`, `dismiss_pending` and `take_over` from the server. The process still connects and syncs, and `transcribe` stays if you configured it.
- An argument the server does not expect stops it from starting, so a typo cannot switch these options off without you noticing.

**Sender intent is respected.** The content of view-once and disappearing messages is not stored, only a placeholder, and no later edit or redelivery of that message replaces it. Messages deleted by their author while the server is running are deleted locally.

**Bounded input and output.** Stored message text is capped at 8000 bytes (plus up to 8000 more for a converted attachment) and names at 100 characters. Results are capped at 200 rows and about 200 KB. SQL is always parameterized, full-text queries have their operators neutralized, and LIKE wildcards are escaped.

**Private files.** The data directory is `0700` and every file `0600`, including SQLite's `-wal` and `-shm` files. Permissions are corrected on every start.

## What it does not do

Read these before you trust it with anything.

- **It does not stop the model from reading your chats and leaking them through another tool.** Any session that has this server plus a way to send data out (web fetch, git push, email, another MCP server) can be talked into exfiltrating what it reads. The untrusted markers protect against instructions inside WhatsApp messages, not against instructions from elsewhere. Mitigation: register the server for one dedicated directory (`--scope local`), use the blocklist and `--max-age-days`, and keep other tools out of that session.
- **The confirmation token does not prove a human approved.** A model can call `send_message` twice by itself. The token only guarantees that the text and recipient cannot change between preview and send. The human check is Claude Code's permission prompt. If you auto-approve `send_message`, the only thing between a prompt injection and your contacts is the model's judgement.
- **The permission prompt shows a number, not a person.** You are expected to check it. The preview includes the saved name when there is one, and a warning when the name was chosen by someone else.
- **Marking content as untrusted is advice to the model, not enforcement.** Models usually respect it. Nothing guarantees they always will.
- **The blocklist has edges.** It excludes a chat, not a person: their messages in group chats stay visible unless you list the group too. If WhatsApp has not yet told the client which LID belongs to a phone number, a chat can be stored under the unknown form until the next start. whatsmeow's own `session.db` keeps contact names and identifiers for everyone, including excluded chats. The list is read when an instance takes the WhatsApp connection (at startup, or when it takes over from another instance): restart all sessions after editing it.
- **Converted attachments are a new way in for injected text.** A transcript or an image description is third-party content and is marked like any message, but spoken or pictured instructions now reach the model where before there was only `[voice note]`. A vision model used for images can itself be steered by text in the picture; OCR cannot.
- **Your converter is outside this project's guarantees.** It receives the decrypted file and can do anything your user can. That file is chosen by whoever sent it, so a bug in the converter's audio or image decoder is reachable by anyone who can message you, once you ask for a conversion. Keep the converter updated and consider leaving `transcribe` on `ask`. If it calls a remote API, the attachment leaves your machine. While conversion is enabled, `messages.db` also holds the keys needed to download attachments not yet converted, only for the kinds you enabled; they are cleared once an attachment is converted, skipped or has failed three times. For a kind you turned off, keys already stored are discarded once the message is older than `--media-max-age-days` (14 by default), so that another session with conversion on can still use the recent ones. Sessions started with different conversion options store different things: use the same options in all of them.
- **`--max-age-days` does not window `search_contacts`.** Your address book is still searchable.
- **Nothing is encrypted at rest.** `messages.db` is plain text. Scrubbing after a blocklist change overwrites freed pages, but it is not a forensic erase and does not touch backups or filesystem snapshots.
- **`sends.log` hashes are not secret for short texts.** An unsalted SHA-256 of "ok" is guessable. The log shows that something was sent and lets you match a text you already know.
- **The rate limit is per process and in memory.** It resets when the server restarts. It lowers ban risk and slows a runaway loop; it is not a hard quota.
- **Disappearing chats lose history.** Because the content of disappearing messages is not stored, those chats show placeholders. The server recognises them by the markers WhatsApp puts on the message or on the chat; a message that arrives without any of them is stored like any other. When a chat has disappearing messages turned on, the history WhatsApp delivers for it is stored as placeholders too, including messages from before it was turned on.
- **The voice note length is the one the sender declared.** The 15 minute limit uses it. The 25 MB limit does not depend on the sender.
- **A hand-over does not wait.** If another session takes the connection while a message is being sent, that send can be reported as failed although it went out. Check the chat before sending it again.
- **No retention policy.** Messages are kept until you delete the database or blocklist the chat.
- **The client is unofficial.** WhatsApp can ban accounts that use it. Edits delivered in newer encrypted formats may not be applied, so an edited message can show its old text.
- **Linux and macOS only.**

## Review history

Before the first public release the code went through two adversarial reviews whose findings were fixed and turned into regression tests (see `internal/*/*_test.go`). From the first: a group member could overwrite other people's stored messages, name-based sending could resolve to an attacker-controlled chat, and the blocklist could be bypassed through LID identifiers. From the second: disappearing messages that arrive without WhatsApp's wrapper were stored with their content, the download size limit could be skipped, and a stray command-line argument silently turned off `--read-only`. A review finding problems is the expected outcome, and there are certainly more. Reports are welcome.
