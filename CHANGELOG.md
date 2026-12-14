# WhatsApp MCP changelog

| Component | Version | Last Updated |
|-----------|---------|--------------|
| whatsapp-mcp | 1.7.0 | 2026-12-14 |

---

## Unreleased

---

## 1.7.0

Released 2026-12-14.

### Search, tools, and voice notes

- Added `around_message_id` and `from_me` filters to `list_messages`, allowed
  `from_me` on its own in `search_messages`, and added double-quoted exact
  phrase search (`"exact phrase"`) to `search_messages`.
- Added `offset` / `next_offset` pagination to `search_contacts`, added clear
  pagination guidance to `list_chats` and `search_contacts` notes when
  `has_more` is true, resolved `@`-mentions inside `quoted_text`, and counted
  linked PN/LID chats once in `session_status`.
- Allowed `download_media` to resolve attachments across verified PN/LID pairs
  within the chat allowlist, deduplicated concurrent downloads of the same
  attachment, surfaced clear errors for expired media (HTTP 404/410), and
  bounded cached filenames safely under Linux path limits.
- Persisted pending PTT voice note transcriptions across restarts, surfaced the
  latest transcription error in `session_status`, classified truncated response
  reads as retryable, and terminated local `whisper` subprocess groups cleanly
  on timeout or shutdown.

### Ingestion, reliability, and performance

- Unwrapped additional WhatsApp message envelopes during history sync
  (`GroupMentionedMessage`, `SpoilerMessage`, `BotForwardedMessage`,
  `AudioStickerMessage`, `LimitSharingMessage`, `QuestionMessage`,
  `QuestionReplyMessage`), handled `REVOKE`, `CIPHERTEXT` and `VIEWED_ONCE`
  history stubs, preserved conversation timestamps and `DisplayName` fallbacks,
  formatted `ProductMessage`, `OrderMessage` and `CommentMessage` bodies, and
  ignored non-conversational control messages (`PinInChat`, `KeepInChat`,
  `MessageHistoryNotice`, `Placeholder`, `StickerSyncRmr`).
- Fixed PN/LID consistency for poll votes, group edits, attached history
  reactions/votes, own account `(ID, LID)` links, `events.Contact` links and
  first-name fallbacks, and mirrored `DeleteForMe` removals from other devices.
- Handled `ConnectFailure`, `ManualLoginReconnect`, `PermanentDisconnect`,
  `OfflineSyncPreview`/`Completed`, and stalled `KeepAliveTimeout` recovery;
  kept `sync_progress` monotonic during overlapping batches; logged ingestion
  and download failures to stderr.
- Added partial SQLite indexes for media eviction, `media_type` filters, and
  pending transcriptions; pre-folded chat/contact search queries in Go; tracked
  media cache bytes in memory to avoid scanning disk on every download; and
  wired `PRAGMA optimize` and connection-level `synchronous=NORMAL`.

### Security and deployment

- Wired `http.Server.BaseContext` so shutdown unblocks open MCP SSE streams
  immediately, coordinated `HistorySync` drain cancellation before closing
  SQLite, and extended loopback `Host` DNS rebinding protection to `/healthz`
  and `/media/{ticket}`.
- Rejected world-writable, directory, or oversized token files, and strengthened
  the AST read-only guard to track renamed client fields, helper returns,
  chained aliases, embedded clients, and `appstate` imports.
- Fixed `deploy/install.sh` to reset saved `--model` when switching
  `--transcribe` providers, omit `--transcribe-lang` when transcription is off,
  accept `B`-suffixed `--media-cache-max` values, raise `TimeoutStopSec` to
  `30`, and tighten systemd hardening.

---

## 1.6.0

Released 2026-12-14.

### Search, tools, and voice notes

- Exposed stored voice note `transcript` values on messages returned by
  `list_messages` and `search_messages`, and updated `search_messages` and
  `list_messages` with `sender_jid` and `media_type` (`image`, `video`,
  `audio`, `document`) filters.
- Updated `search_messages` to index attachment filenames, support trailing `*`
  prefix matching (`word*`), allow sorting by `recent` instead of `relevance`,
  and paginate with `offset` / `next_offset`.
- Added accent-folded `list_chats` and `search_contacts` matching, merged
  verified PN/LID contact pairs with `linked_jid`, `has_more`, and
  untrusted-content notes, and made `list_chats(picture: true)` return both
  JSON text and image content blocks.
- Restricted automatic voice note transcription to push-to-talk (PTT) voice
  messages up to 25 MiB (skipping generic audio files) and moved transcription
  to a bounded background queue with automatic retries on transient errors and
  clean shutdown draining.

### Ingestion, concurrency, and media cache

- Ingested video notes (`PtvMessage`), locations and live locations, contact
  vCards, group invites, encrypted reactions (`EncReactionMessage`), and
  group/business name events, plus `InlineContacts` and `Pushnames` during
  history sync.
- Batched history sync writes in transactions, preserved quoted-message fallback
  previews (`quoted_text`), reconciled out-of-order deletions and poll votes
  across verified PN/LID addresses, and resolved cross-address display names
  respecting allowlist scoping.
- Split SQLite reads onto a dedicated read-only pool so tool calls do not stall
  behind history sync writes.
- Added `--media-cache-max` (`WHATSAPP_MEDIA_CACHE_MAX`, default `10GiB`, `0` to
  disable eviction) with LRU eviction of cached attachments, startup cleanup of
  interrupted `.download-*` files, MIME sniffing for large-file URLs, and
  untrusted-data warnings inside inline `download_media` text blocks.

### Reliability, security, and deployment

- Reported `sync_progress`, `logged_out`, and terminal disconnect reasons
  (`stream_replaced`, `temporary_ban`, `client_outdated`) in `session_status`
  without claiming automatic reconnection on terminal states.
- Hardened the streamable HTTP transport (`SessionTimeout` of 1 hour,
  `PropagateRequestCancellation`, 4 MiB request cap) and added AST-based
  read-only verification over all whatsmeow calls.
- Updated `deploy/install.sh` to validate flags and persist options in
  `/etc/whatsapp-mcp/install.conf` across updates.

---

## 1.5.0

Released 2026-12-14.

- The pairing QR code is now drawn without a separate library. It encodes
  the same content as before. If it cannot be drawn, the raw code is still
  printed, with instructions to paste it into any QR generator.

---

## 1.4.0

Released 2026-12-14.

- Updated dependencies: the MCP Go SDK to 1.9.1, the SQLite driver to
  1.64.0 and `golang.org/x/*`. This fixes GO-2026-7051 in `golang.org/x/net`,
  an excessive-CPU bug reachable when fetching profile pictures. whatsmeow
  is already the latest revision.
- Long tool calls now receive periodic SSE keep-alives, so proxies do not
  drop idle response streams.

---

## 1.3.0

Released 2026-12-14.

---

## 1.2.0

Released 2026-12-14.

- Read and search both addresses of a conversation when WhatsApp confirms
  the link. See import limits, unresolved gaps and message and page totals.
- Save a checkpoint to read new arrivals, including late deliveries. Filter
  search by date, sent or received messages, and current reaction emoji.
- Look up group members, admins, settings and profile pictures on demand
  through `list_chats`. All six tools remain read-only.
- Optionally limit agent access to exact chat IDs with `WHATSAPP_ALLOWED_CHATS`.
- Fixed uncached downloads that whatsmeow could not identify. Files over
  8 MiB stream through temporary authenticated loopback links.
- Check the WhatsApp Web revision when connecting. A rejected pairing
  can no longer report success when the QR channel closes.

---

## 1.1.0

Released 2026-12-11.

### Fixed: messages are recorded the way they read on the phone

History reaches a linked device once, while it is being linked, so these were
fixed before the first link on the server rather than after.

- An edit corrected nothing: it was stored as a blank message of its own and
  the original kept the old text. Edits now replace the original's text and
  mark it `edited`. Only the author's edits count, as on the phone.
- A deletion left the deleted text readable, next to a stray
  `[message deleted]` line. The message now disappears, and its text,
  transcript and downloaded attachment are erased.
- WhatsApp's own bookkeeping (disappearing-message timers, key exchanges,
  history sync notices) was stored as blank messages. It is now dropped.
- In group history the group itself was recorded as the sender whenever the
  sender was in the message's participant field rather than its key, which is
  the usual case. The sender is now read from either, and left unknown rather
  than guessed.
- History skipped the unwrapping live messages get, so messages in chats with
  disappearing messages on, and documents sent with a caption, lost their type
  and attachment. Both paths now unwrap the same way, album items included.
- Push names in history are now kept, except ones that are a number.
- Attachments were stored with the full URL and downloaded with its query
  string cut off, while whatsmeow expects the direct path exactly as WhatsApp
  issued it. The direct path is now stored and passed whole.
- `quoted_id` was never filled in. Replies now carry it, plus `quoted_text`,
  the start of the message they answer.
- A history sync batch ran under a 30 second budget meant for single
  messages, so a large one could be cut off partway. It now has 10 minutes.
- A poll read as `[poll]`, and only the third of its six versions was
  recognised. Every version now reads as its question and options, and votes,
  from history and live, are counted on the poll with who chose what, instead
  of each live vote becoming a `[poll vote]` message of its own. Options added after
  the poll was sent count too. Shared poll results and events read as text,
  and answers to an event invitation, which carry nothing readable, are
  dropped.
- Business and bot messages (buttons, lists, templates, interactive messages
  and carousels) read as their text, their choices and the link, number or
  code a button carries, instead of `[interactive message]` or nothing. A
  reply to one reads as the choice tapped.
- A view-once photo, video or voice note sent to this account was dropped:
  WhatsApp sends a linked device only a view-once mark, without the content,
  and whatsmeow reports it as an unavailable message. It is now
  recorded as a view-once message that can only be opened on the phone. One
  that does arrive with its attachment is marked `view_once`, and the
  attachment is neither kept, downloaded nor transcribed.
- @-mentions read as a bare number, which in a group is usually an anonymous
  LID that looks like a phone number. Who a message mentions is now recorded,
  and reads show the person's name in the text where it is known, plus a
  `mentions` list. Only what WhatsApp marked as a mention is rewritten.

### Changed: reading

- Reactions are no longer messages. They are attached to the message they
  react to, one per person, and `list_messages` includes them only with
  `include_reactions`. Reaction rows written by older versions are hidden.
- `list_messages` pages with `cursor` instead of `offset`, so messages
  arriving between calls no longer shift a page. It reports `has_more`,
  `next_cursor` and the span the page `covered`, and its note says in words
  when the page is not the whole range.
- `search_messages` and `list_chats` report `has_more`, and `list_chats` gives
  `next_offset`. Order no longer varies between calls for messages or chats
  with the same timestamp.

### Changed: releases are automatic

Every push to `main` that changes the binary is released as the next minor
version, with this section as its notes. Tags are no longer pushed by hand.

### Breaking: one server, one agent

The server now has a single deployment: a Linux server where it runs as its
own systemd service and serves a local agent (Hermes) running as another user.

- HTTP only, on loopback only. The stdio mode is gone, and a listen address
  that is not loopback is refused. `--http` defaults to `127.0.0.1:8787`.
- The bearer token comes from `--token-file`, never a flag, so it does not show
  up in `ps`. A token file readable by every user, or shorter than 32
  characters, is refused. `--token` and `--public-host` are refused by name.
- The server refuses to start until the device is linked, instead of drawing
  QR codes into the service log.
- `download_media` returns the attachment's contents (image, audio or an
  embedded file, up to 8 MB) instead of a path the agent cannot read.
- Transcription keeps `local` and `groq`; `openai` and `elevenlabs` are gone.
  The `local` error message now names openai-whisper and ffmpeg, which is what
  it actually runs.
- `deploy/install.sh` downloads and verifies the release, puts the token in
  `/etc/whatsapp-mcp/token` for the agent's user and passes it to the service
  with `LoadCredential`, configures transcription, and doubles as the update
  path. The unit is further hardened.
- Releases and CI are Linux amd64 only. The README is rewritten for this
  deployment. `CONTRIBUTING.md`, `FUNDING.yml` and the repository topics are
  removed.

---

## 1.0.0

First release from this fork, 2026-12-11.

### Breaking: read-only

Sending is gone from the code, not switched off. The server reads your history
and never writes to WhatsApp.

- Removed the tools `send_message`, `send_file`, `send_voice_note`,
  `send_audio` and `speak_message`. Six read tools remain.
- Removed auto-reply (`--agent-chat` and the `--agent-*` flags), spoken
  replies (`--voice`, `--voice-id`) and the send guard with its flags
  (`--allow-send`, `--send-to`, `--rate-limit`, `--send-dir`) and audit log.
  Passing any of these flags now stops startup with an error that says why.
- Removed the Claude Code channel in `channel/`. It existed to reply in
  WhatsApp, which needs sending.
- The server instructions tell the model it cannot send, so it drafts a reply
  for you instead.
- A test fails if any whatsmeow call that writes, such as `SendMessage` or
  `Upload`, appears in the source again.

An existing `audit.log` is left where it is and no longer written.

### Distribution

- The npm package is gone. It downloaded the upstream author's release
  binaries, which still contain sending. Install from this repository's
  GitHub Releases or with `go install` instead; the README shows both.
- The Go module path is now `github.com/victorgmbraga/whatsapp-mcp`, so
  `go install` and `deploy/install.sh` build this code rather than upstream's.
- Releases ship `.tar.gz` archives (which keep the executable bit), a `.zip`
  for Windows and a `SHA256SUMS` file. The release workflow runs the tests
  before building.
- Removed the stale prebuilt binary in `npm-platform/`, which still contained
  sending.

### Fixes

- Downloaded attachments are named after their message id as well as their
  original name, so two files called `invoice.pdf` in one chat no longer
  overwrite each other.

---

## 0.1.0

First release.

### What it does

Gives any AI agent access to your personal WhatsApp. Search your whole history,
read any conversation, transcribe voice notes, and send messages, from Claude
Code, Claude Desktop, Cursor, VS Code, Windsurf, Zed, Cline, Codex CLI, Gemini
CLI, or over HTTP from Claude.ai and ChatGPT.

### Install

One binary. Go 1.26 or newer and nothing else. No Python, no uv, no ffmpeg, and
no C compiler on Windows.

```bash
go install github.com/thenavidm/whatsapp-mcp/cmd/whatsapp-mcp@latest
whatsapp-mcp login
```

### Search

- Full text search over every message, using SQLite FTS5.
- Ranked by BM25, so the best match comes first rather than the most recent.
- Highlighted snippets, so you can see why something matched.
- Accents fold, so `jose` finds `José`.
- Indexes on every filtered and sorted column.
- A real contacts table, with push names and business names resolved.

### Voice notes

- Transcribed into searchable text, indexed automatically.
- Four providers, you pick: `local` whisper, Groq, ElevenLabs, OpenAI.
- Off by default. A default install uploads nothing.
- API keys come from the environment, never from flags.
- WhatsApp voice notes are already Ogg Opus, so no conversion and no ffmpeg.

### Sending, and the safety model

- Read-only unless started with `--allow-send`.
- Previews first. Nothing sends until a second call with `confirm`.
- `--send-to` limits sending to named chats.
- Rate limited, ten a minute by default.
- Every attempt appended to an audit log the agent cannot read or edit.

### Remote access

- `--http` serves streamable HTTP for Claude.ai, ChatGPT and any client that
  needs a URL rather than a local command.
- A bearer token is mandatory. Serving without one is refused.
- Tokens are compared in constant time, and the `Bearer` scheme is required.
- Binds loopback by default, and warns when it does not.
- Unauthenticated `/healthz`, so a tunnel can be tested without exposing the
  token.

### Tools

Six, each declaring read or write annotations and an output schema:
`search_messages`, `list_messages`, `list_chats`, `search_contacts`,
`session_status`, `send_message`.

### Under the hood

- One process owns the database. No bridge, no second language, no local HTTP
  hop between components.
- Pure Go SQLite, no cgo, so it cross compiles to macOS, Linux and Windows.
- Unix integer timestamps rather than strings.
- No enforced foreign key on messages, because history sync delivers messages
  before their chats and an enforced reference drops them silently.
- The QR code draws to stderr, never stdout, because stdout carries the MCP
  protocol in a single binary.

### Tests

27 tests. They cover FTS5 availability, BM25 ordering, accent folding, FTS
syntax injection, upsert idempotency, orphan messages, index freshness, a real
MCP client and server protocol handshake, tool annotations, structured output,
every send guard, transcription provider selection and request shapes, readable
API errors, and every unauthenticated HTTP shape.

### Known limits

- Not yet verified against a live WhatsApp account.
- Sending media and voice notes is not implemented yet, only text.
- Claude.ai and ChatGPT need a public URL, so a tunnel is required.
