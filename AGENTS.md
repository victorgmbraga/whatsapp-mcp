# Working on whatsapp-mcp

For agents editing this repository. Users read the README.

## What this is

A Go binary that links to WhatsApp as a companion device, the same protocol
WhatsApp Web uses, and exposes its history over MCP, read-only. It is distributed
as prebuilt binaries on GitHub Releases, with a `SHA256SUMS` file, or built with
`go install`. There is no npm package: the old one downloaded the upstream
author's binaries, which can still send.

```
cmd/whatsapp-mcp/     entry point
internal/wa/          the WhatsApp client and media handling
internal/mcpserver/   tool registration
internal/store/       local message history
internal/transcribe/  voice note transcription, optional
deploy/               systemd install script for a server
```

## Non-negotiables

**This server is read-only. Do not add sending back.**

Sending was removed from the code, not switched off: no send tools, no
auto-reply, no spoken replies, no flag that turns any of it on. Reasons:

- The point of this server is reading your own history.
- A WhatsApp inbox is the most injectable surface there is. Every message is
  text a stranger chose, and a message in a group can instruct a model to
  forward private history somewhere. Without a way to send, that forward
  cannot happen through WhatsApp.
- A wrong send goes to a named human being who knows you, cannot be unsent, and
  costs a relationship rather than a deleted post.
- WhatsApp bans accounts for automated behavior. A wrong send risks the number.

That covers anything that writes into WhatsApp under the user's name: messages,
uploads, reactions, edits, deletions, read receipts, typing indicators, group
changes. When a user wants a reply, the model drafts it and the user sends it.

**The test is the defence, not the README.** `internal/wa/readonly_test.go`
fails if any whatsmeow write call appears in the source, and
`internal/mcpserver/server_test.go` fails if a tool outside the six known reads
is registered. Do not loosen either to make a change pass.

**Releases come only from this repository.** Pushing a `v*` tag runs
`.github/workflows/release.yml`, which tests, builds every target and publishes
the archives with checksums. Do not point any install path, script or doc at
another repository's binaries or module path.

## Before claiming it works

```bash
go build ./... && go test ./...
```

A green suite is not a working server. Link a test device and run the real
handshake before saying it works.
