# Working on whatsapp-mcp

For agents editing this repository. Users read the README.

## What this is

A Go binary that links to WhatsApp as a companion device, the same protocol
WhatsApp Web uses, and exposes its history over MCP, read-only.

It has exactly one deployment: a Linux x86_64 server (srv2144729) where it runs
as the systemd service `whatsapp-mcp`, user `whatsappmcp`, and serves the
Hermes agent, user `hermes`, over HTTP on 127.0.0.1:8787. `deploy/install.sh`
sets that up from a GitHub Release of this repository, checked against
`SHA256SUMS`. There is no npm package and no build for other platforms.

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

**The agent never gets the service's files.** The two run as different users
on purpose: `session.db` is a live credential, and an agent that can read it
can send through another client. Keep HTTP on loopback with a token read from a
file, and return attachment contents, not paths. Do not add a stdio mode, a
`--token` flag or a non-loopback listener.

**The test is the defence, not the README.** `internal/wa/readonly_test.go`
fails if any whatsmeow write call appears in the source, and
`internal/mcpserver/server_test.go` fails if a tool outside the six known reads
is registered. Do not loosen either to make a change pass.

**History arrives once.** WhatsApp sends past conversations to a device only
while it is being linked, and never again. A message the ingest path records
wrongly stays wrong until the device is unlinked and linked again. So changes
to `internal/wa/ingest.go` get a test with the shape whatsmeow really
delivers, for live messages and for history alike; both go through `record`.
Edits, deletions, reactions and poll votes name an earlier message and are
applied to it, never stored as messages of their own. A view-once attachment is
never stored, downloaded or transcribed.

**Releases come only from this repository, and only from CI.** Every push to
`main` that changes the binary runs `.github/workflows/release.yml`: it tests,
takes the next minor version, moves the changelog's `## Unreleased` section
under it, commits that, tags, builds and publishes the archive with checksums.
Never tag by hand. Record what a change means for the user under
`## Unreleased` in `CHANGELOG.md`, since that becomes the release notes. Never
release a major version: it would change the Go module path. Do not point any
install path, script or doc at another repository's binaries or module path.

## Dependencies

Keep them few. Every module runs in the process that holds the session's
credential. Before adding one, check whether a few dozen lines of our own would
do: `internal/wa/qr.go` replaced a QR terminal library that way.

whatsmeow has no tagged versions, and Dependabot is told to leave it alone.
Update it by hand with `go get go.mau.fi/whatsmeow@main`, and read the diff
between the old and the new commit before merging: it is the code that holds
the session.

GitHub Actions are pinned to a commit hash, with the version in a comment,
because a tag can be moved to other code. Keep them that way. Dependabot
updates both.

## Before claiming it works

```bash
go build ./... && go test ./...
```

CI also runs `govulncheck` at the version pinned in `.github/workflows/ci.yml`.
Run it the same way after changing a dependency.

A green suite is not a working server. Link a test device and run the real
handshake before saying it works.
