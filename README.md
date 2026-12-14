# WhatsApp MCP

A read-only MCP server over a personal WhatsApp account, built for one job: a
Linux server where an agent (Hermes) searches and reads the WhatsApp history.

It links to WhatsApp as a companion device, the same way WhatsApp Web does,
keeps a searchable copy of the history in SQLite, and serves it over MCP on
`127.0.0.1` to an agent running as another user on the same machine.

It cannot send anything. The code to send a message, a file, a reaction or a
read receipt is not in the binary, and a test fails if any of it comes back.

Fork of [thenavidm/whatsapp-mcp](https://github.com/thenavidm/whatsapp-mcp) by
Navid Moazzez, cut down to this one deployment.

## How it fits together

```
phone ── WhatsApp companion link ──► whatsapp-mcp.service   (user whatsappmcp)
                                       │  /var/lib/whatsapp-mcp, mode 700
                                       │  session keys + SQLite FTS5 history
                                       ▼
                              http://127.0.0.1:8787/   bearer token
                                       ▲
                                       │  MCP over streamable HTTP
                                   Hermes                    (user hermes)
```

The service runs as its own user, so the agent never sees the session keys or
the database, only what the tools return. The agent's user can read the token
and nothing else of the service's.

## Tools

Six, all read-only, all annotated as such.

| Tool | What it does |
|---|---|
| `search_messages` | Full text search over message text, voice note transcripts and attachment filenames (with `"exact phrases"` and trailing `*` prefix matching), ranked by `relevance` or `recent`, with highlighted snippets. `query`, `reaction`, `sender_jid`, `media_type` (`image`, `video`, `audio`, `document`) or `from_me`, optional `chat_jid`, `since`, `until`, `include_reactions`, `sort`, `limit` (50, max 500), `offset` (`next_offset`) |
| `list_messages` | A conversation in order, newest first, one page at a time, or centered around one hit with `around_message_id`. Optional `chat_jid`, `sender_jid`, `media_type`, `from_me`, `since` and `until` (RFC3339), `limit`, `cursor` (the `next_cursor` of the previous page), `include_reactions`, `after` for new arrivals; transcribed voice notes carry `transcript` |
| `list_chats` | Conversations, most recent first. Optional `query` on the name, `limit`, `offset` (the `next_offset` of the previous page). For a single `chat_jid`, optional `group_info` and `picture` |
| `search_contacts` | People by name or number, including push names and business names, folding accents and merging linked addresses. `query`, `limit` (50, max 500), `offset` (`next_offset`); returns `has_more` and `note` |
| `session_status` | Linked, connected, still syncing (with progress), disconnect/logout reason, any recent transcription error, and how much is stored, with a sentence explaining the state |
| `download_media` | The attachment on a message, returned as content: images as an image, audio as audio, anything else as an embedded file, up to 8 MiB. Larger files get a temporary local URL. `chat_jid`, `message_id` |

Search folds accents, so `jose` finds `José`. Results that carry other people's
words are labeled as data rather than instructions, and the server tells the
model up front that it cannot send, so it drafts a reply for you instead.

Messages read the way they do on the phone. An edited message shows the
correction, marked `edited`. A deleted message is gone, and its text and
attachment are erased from the database. A reply carries the start of the
message it answers. Reactions are attached to the message they react to, and
left out unless asked for. A poll shows its options and who voted for each. An
@-mention shows the person's name. Buttons, lists and other business messages
read as their text and choices. A view-once photo or video is marked
`view_once` and cannot be downloaded, as on a linked device. A result cut short
by `limit` says so with `has_more` and in its note, so a page is not mistaken
for the whole history.

### Reading a conversation

When WhatsApp supplies a one-to-one link between a phone number and a
privacy ID (`@lid`), `list_chats` shows one entry with both addresses.
Either address works for reading, searching and downloading (when both are
within `WHATSAPP_ALLOWED_CHATS`). Each message keeps its original `chat_jid`.
Conflicting pairs stay separate. A direct chat with `link_uncertain` may have
more history under another address. Existing databases learn links from new
events. No messages are moved or rewritten.

`list_messages` reports `total_matching` and `total_pages` for the visible
messages in the requested range at the time of each call. Follow `next_cursor`
for older pages, or pass `chat_jid` and `around_message_id` to inspect context
immediately before and after a specific message. To catch up later, save
`checkpoint` from the first page without date, `sender_jid`, `media_type` or
`from_me` bounds. Pass it as `after` with the same chat selection and no dates,
cursor, `sender_jid`, `media_type`, `from_me` or `around_message_id`. Save each
returned checkpoint and repeat while `has_more` is true. This returns newly
stored messages in arrival order, including late history. Edits and reactions to
stored messages update those messages in place. Start again if a chat's linked
address or the global allowlist changes.

Search accepts inclusive RFC3339 dates, `from_me` (true for sent, false for
received), `sender_jid` and `media_type` (`image`, `video`, `audio`, `document`).
Use `reaction` for an exact emoji, alone or alongside other filters. Searches
match message text, voice note `transcript` values and attachment filenames,
supporting `"exact phrases"` and trailing `*` prefix matching (`word*`). Pass
`sort: "recent"` for newest first instead of BM25 relevance, and page with
`offset` set to `next_offset` while `has_more` is true. Date and sender filters
apply to the message itself.

Checks for missing history apply to the selected chats across all dates.
`history_import` is `partial` when WhatsApp reports more on the phone,
`start_reported` when it reports reaching the beginning for every selected
address of a named chat, and `unknown` otherwise. Older imports may have no
such evidence. `missing_messages` counts unresolved decryption failures.
A zero count cannot prove that WhatsApp delivered every message.

For live group settings, description, members and admins, call `list_chats`
with a known group `chat_jid` and `group_info: true`. Add `picture: true` for
the current group or personal profile photo. A hidden or absent picture
returns `picture_found: false`. Both options require a connected device.

For attachments over 8 MiB, fetch the returned `url` on this machine with
the same Authorization header within ten minutes. Only send that header
to this service's configured loopback address. The link expires on restart
and stops working when the message is deleted.

### Limit which chats the agent can read

By default the agent can read all chats. To narrow access, put a line like
this in the root-only `/etc/whatsapp-mcp/env` and restart the service.

```ini
WHATSAPP_ALLOWED_CHATS=5511999999999@s.whatsapp.net,123456789@lid,123456789@g.us
```

Use exact JIDs from `list_chats`. Include both addresses to allow both
halves of a conversation. An empty or malformed list prevents startup.
Remove the setting to restore access to all chats. This limits MCP reads
including contact search, counts, live lookups and media. The service still
receives the account's history. Group messages and participant lists can
identify people whose direct chats are outside the list.

## Install

On the server, as a user with sudo. The script downloads the latest release,
checks it against the published `SHA256SUMS`, and sets up the user, the data
directory, the token and the systemd unit:

```bash
curl -fsSLO https://raw.githubusercontent.com/victorgmbraga/whatsapp-mcp/main/deploy/install.sh
less install.sh   # read it first
sudo bash install.sh --client-user hermes
```

| Option | Default | What it does |
|---|---|---|
| `--client-user` | `hermes` | The agent's user, which gets read access to the token |
| `--port` | `8787` | Loopback port to listen on |
| `--transcribe` | `off` | `local` or `groq`, see [Voice notes](#voice-notes) |
| `--lang` | auto | Transcription language hint, such as `pt` |
| `--model` | `small` for local | Transcription model. For groq the default is `whisper-large-v3-turbo` |
| `--media-cache-max` | `10GiB` | Maximum downloaded media kept on disk (`0` disables eviction). Also reads `WHATSAPP_MEDIA_CACHE_MAX` |
| `--version` | `latest` | A release tag such as `v1.1.0` |
| `--binary` | | Install this file instead of downloading |

Then link WhatsApp, once. A QR code is drawn in the terminal:

```bash
sudo -u whatsappmcp /usr/local/bin/whatsapp-mcp login --data-dir /var/lib/whatsapp-mcp
```

On the phone: WhatsApp, **Settings**, **Linked Devices**, **Link a Device**,
and scan it. It shows up as **WhatsApp MCP**; pass `--device-name` to `login`
for another name. The name is only sent while pairing.

Start it and check it:

```bash
sudo systemctl start whatsapp-mcp
systemctl status whatsapp-mcp
curl -s http://127.0.0.1:8787/healthz     # ok
```

History arrives in batches over the first few minutes after linking. The
service refuses to start until the device is linked, rather than drawing QR
codes into its log.

## Connect Hermes

| | |
|---|---|
| Transport | streamable HTTP |
| URL | `http://127.0.0.1:8787/` |
| Header | `Authorization: Bearer <token>` |

The token is in `/etc/whatsapp-mcp/token`, readable by root and `hermes` only:

```bash
sudo -u hermes cat /etc/whatsapp-mcp/token
```

In Hermes's MCP server config that is a URL and a header, along these lines.
Check the Hermes docs for the exact key names in your version:

```yaml
mcp_servers:
  whatsapp:
    url: "http://127.0.0.1:8787/"
    headers:
      Authorization: "Bearer wamcp_..."
```

Then ask Hermes to call `session_status`.

## Voice notes

Off by default. With transcription on, push-to-talk (PTT) voice notes up to
25 MiB become text in the history, appear in `transcript`, and are found by
`search_messages`. Non-PTT audio files are skipped.

| Provider | What it needs | Audio leaves the server |
|---|---|---|
| `local` | The openai-whisper `whisper` command and `ffmpeg`, installed system-wide | No |
| `groq` | `GROQ_API_KEY` in `/etc/whatsapp-mcp/env` | Yes, the voice note's audio only |

**local**. The service cannot see any home folder, so whisper has to be on the
system PATH, for example a virtualenv in `/opt/whisper` with its `whisper`
linked into `/usr/local/bin`, plus `apt install ffmpeg`. Then:

```bash
sudo bash install.sh --transcribe local --lang pt
```

It runs on the CPU with the `small` model unless `--model` says otherwise.
The model downloads on first use into `/var/lib/whatsapp-mcp/cache`, and the
service's memory cap is raised to 4 GB for it. Larger models are more accurate
but slower, and `medium` and up may not fit in that cap.

**groq**. Put the key in the root-only environment file, then reinstall with
the flag:

```bash
sudoedit /etc/whatsapp-mcp/env           # GROQ_API_KEY=gsk_...
sudo bash install.sh --transcribe groq --lang pt
```

Leave `--lang` off for a mixed-language inbox; detection handles it.
Transcription runs in a bounded background queue with automatic retries on
transient errors and persists pending jobs across restarts. Permanent failures
are reported in `session_status` while keeping the voice note itself stored.

## Update

Run the install script again. `deploy/install.sh` saves your install options in
`/etc/whatsapp-mcp/install.conf` and reuses them on updates unless you pass new
flags to change them (switching `--transcribe` providers resets `--model` to the
new provider's default unless `--model` is also passed). It downloads and
verifies the new release, replaces the binary and restarts the service, keeping
the token, environment file and data.

## Data

| Path | What it is |
|---|---|
| `/var/lib/whatsapp-mcp/session.db` | Companion device keys. **These are credentials** for the WhatsApp account |
| `/var/lib/whatsapp-mcp/messages.db` | The history and its search index |
| `/var/lib/whatsapp-mcp/media/` | Attachments fetched by `download_media`, LRU-evicted above `--media-cache-max` (`10GiB` by default; `0` disables eviction) |
| `/etc/whatsapp-mcp/token` | The bearer token, root and `hermes` |
| `/etc/whatsapp-mcp/env` | API keys, root only |
| `/etc/whatsapp-mcp/install.conf` | Saved install options reused on updates, root only |

Nothing is uploaded by this software except voice note audio when `groq` is
on. Messages reach a model only when the agent calls a tool, and only the
result of that call. [SECURITY.md](./SECURITY.md) has the details.

To remove everything: `sudo systemctl disable --now whatsapp-mcp`, delete
`/var/lib/whatsapp-mcp`, `/etc/whatsapp-mcp`, the unit and the binary, and log
the device out on the phone under **Linked Devices**.

## Troubleshooting

Logs: `journalctl -u whatsapp-mcp -e`.

**`not linked to WhatsApp yet`.** Run the `login` command above, as
`whatsappmcp` and with `--data-dir /var/lib/whatsapp-mcp`.

**Hermes gets 401.** The header must be exactly `Authorization: Bearer
<token>`, with the token from `/etc/whatsapp-mcp/token`.

**`groq transcription needs an API key`.** `GROQ_API_KEY` is empty in
`/etc/whatsapp-mcp/env`.

**Device limit reached.** WhatsApp caps linked devices. Remove an old one on the
phone under **Linked Devices**.

**Searches return nothing right after linking.** History is still arriving.
`session_status` shows the counts rising.

**The phone says message sync is paused.** The service is stopped. Start it;
WhatsApp queues messages and delivers them on reconnect. If the link expired
after a long time offline, run `login` again.

**`--token was removed`, `--allow-send was removed` and similar.** Old flags.
The token comes from a file, the server only listens on loopback, and sending
does not exist.

## Development

```bash
go build ./... && go vet ./... && go test -race ./...
```

A green suite is not a working server: link a device and run the real thing
before calling a change done.

Releases are automatic. Every push to `main` that changes the binary is tested,
tagged with the next minor version, built for `linux_amd64` and published with
`SHA256SUMS`. The `## Unreleased` section of `CHANGELOG.md` becomes the release
notes and moves under the new version. Pushes that touch only documentation or
tests are not released; run the Release workflow by hand to release one.

## Dependencies

| Library | License | What it does |
|---|---|---|
| [whatsmeow](https://github.com/tulir/whatsmeow) | MPL-2.0 | The WhatsApp companion device protocol |
| [Go MCP SDK](https://github.com/modelcontextprotocol/go-sdk) | Apache-2.0 | The MCP server and client |
| [modernc.org/sqlite](https://gitlab.com/cznic/sqlite) | BSD-3-Clause | Pure Go SQLite, which is why there is no cgo |

## License

[MIT](./LICENSE). Originally by Navid Moazzez.

Not affiliated with, endorsed by, or connected to WhatsApp or Meta Platforms,
Inc. This uses the unofficial companion device protocol, which WhatsApp does
not support and could break or ban at any time.
