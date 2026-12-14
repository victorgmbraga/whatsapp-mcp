# Security

This software links to your WhatsApp account and keeps a copy of your message
history. That is a serious thing to run, so this page says plainly what it
does, what protects you, and what it cannot protect you from.

## Reporting a vulnerability

Use GitHub's private vulnerability reporting: open the
[Security tab](https://github.com/victorgmbraga/whatsapp-mcp/security/advisories/new)
and click **Report a vulnerability**.

That keeps the report private until a fix exists, which a public issue does
not. Include what you found and how to reproduce it.

Please do not open a public issue for a security problem.

## The threat this is built around

Every message in a WhatsApp inbox is text written by somebody else. An agent
that can read that text and also send messages can be attacked through it:
somebody puts instructions in a group chat, your agent reads them while
summarizing, and acts on them.

This is [the lethal trifecta](https://simonwillison.net/2025/Jun/16/the-lethal-trifecta/):
private data, untrusted content, and a way out. Every WhatsApp MCP server has
this exposure. Most name it in a README and stop there.

## What actually stops it

Removing the way out. This server cannot write to WhatsApp at all: no
messages, files, voice notes, reactions, edits, deletions or read receipts.
There is no flag that turns sending on, because the code that would send is
not in the binary. Earlier sending flags such as `--allow-send` are refused at
startup by name.

A test walks the source and fails if any whatsmeow call that writes, such as
`SendMessage` or `Upload`, appears anywhere outside a test. Every advertised
tool is annotated read-only, and a second test fails if a tool outside the
known list of six reads is registered.

The model is told in the server instructions that it cannot send, so it drafts
a reply for you rather than promising one. Message text returned to it is also
labeled as data rather than instructions. That is a mitigation, not a fix.

What read-only does not cover: anything else your agent can do. If the same
session can write files, browse or use other tools, an injected message can
still try to steer those. Read what your agent does with what it reads.

## Isolation from the agent

The service runs as its own user, `whatsappmcp`, and the agent as another,
`hermes`. The session keys, the database and downloaded media sit in
`/var/lib/whatsapp-mcp`, mode 700, so the agent cannot read them even with a
shell. This matters because `session.db` is a live credential: anyone holding
it can act as the account, including sending, which would undo read-only.

For the same reason `download_media` returns the file's contents rather than
its path. For large files the service issues a ten-minute encrypted ticket
for a message. The loopback download route requires the same bearer header
and checks the chat permissions, deletion and view-once status again.
The optional `WHATSAPP_ALLOWED_CHATS` list limits what the agent reads.
An allowed group still exposes its participants and their names.

## The network

The server listens on loopback only. A listen address that is not a loopback
IP or `localhost` is refused at startup, so nothing reaches it from the
network, and loopback `Host` header DNS rebinding protection applies across
every HTTP route (`/`, `/media/{ticket}`, and `/healthz`).

Loopback is shared by every user on the machine, so a bearer token is still
mandatory. It is read from a file, never a flag, because every user can see a
process's arguments in `ps`. A token file readable or writable by other users,
a directory, oversized, or shorter than 32 characters is refused.
`deploy/install.sh` keeps it at `/etc/whatsapp-mcp/token`, owned by root and
readable by the agent's group, and hands the service a private copy with
systemd's `LoadCredential`.

Tokens are compared in constant time, and the `Bearer` scheme is required, so
a bare token is rejected.

`/healthz` needs no token, returns `ok`, and reveals nothing.

## Your data

| Path | What it is |
|---|---|
| `/var/lib/whatsapp-mcp/messages.db` | The history and its search index |
| `/var/lib/whatsapp-mcp/session.db` | Companion device keys. **These are credentials** |
| `/var/lib/whatsapp-mcp/media/` | Attachments fetched by `download_media` |
| `/etc/whatsapp-mcp/token` | Bearer token, root and the agent's group |
| `/etc/whatsapp-mcp/env` | API keys, root only |

Nothing is uploaded by this software. No telemetry, no phone home.

Two exceptions:

**Transcription with groq.** The audio of a voice note is uploaded to
transcribe it. Nothing else is. With `local`, nothing leaves the server.

**The agent.** Anything a tool returns enters the agent's conversation with
its model, and that conversation goes to whoever runs the model.

## The service

`deploy/install.sh` downloads the release and installs it only if it matches
the published `SHA256SUMS`. The unit runs with no capabilities and
`NoNewPrivileges`, `ProtectSystem=strict`, `ProtectHome`, `PrivateTmp`,
`PrivateDevices`, `ProtectProc=invisible`, one writable path, restricted
namespaces, realtime and syscalls (`@system-service`), `MemoryDenyWriteExecute`
(unless local Python whisper is enabled), restricted address families, a 077
umask and a memory cap.

The session database is a live credential for the WhatsApp account. Anyone
with root on this server can act as it. Treat the server accordingly.

## What this cannot protect you from

**Prompt injection is not solved.** It cannot make this server send, but it
can still steer whatever else your agent is able to do.

**WhatsApp can ban your number.** This uses the companion device protocol,
which WhatsApp does not support for automation. Sending in volume is the
fastest way to get flagged; this server never sends, but staying connected as
an unofficial client is still automation.

**A compromised machine is a compromised account.** The session keys sit on
disk, because they have to.

**Not affiliated with WhatsApp or Meta.**

## Good-faith research

Read, run and pull apart anything here. Nobody but the maintainer can change
this repository, so nothing you do while investigating puts it at risk.

The care is owed to the service the tool talks to, not to the code. When
testing, use your own account and your own data. Do not point it at somebody
else's, and do not hammer a shared API to the point where other people notice.
If a test could affect anyone but you, stop and send a private report first.

Research done in that spirit is welcome, and nothing here is a trap.
