package store

// schema is applied on every open. Every statement is idempotent.
//
// Three deliberate choices:
//
//  1. Timestamps are INTEGER unix seconds, not TIMESTAMP. They sort correctly,
//     they index, and they carry no timezone ambiguity.
//  2. Every column that is filtered or ordered on has an index. The reference
//     implementation has none, so it sorts the whole message table on every
//     list call.
//  3. Message bodies are mirrored into an FTS5 index. The reference does
//     LIKE '%term%' over lowercased content, which cannot use an index at all
//     and offers no phrase, boolean or ranked search.
//
// Foreign keys are deliberately not enforced. WhatsApp history sync delivers
// messages and chat metadata in no guaranteed order, and an enforced
// chat_jid reference silently drops messages that arrive before their chat.
const schema = `
PRAGMA journal_mode = WAL;
PRAGMA synchronous = NORMAL;
PRAGMA foreign_keys = OFF;
PRAGMA busy_timeout = 5000;

CREATE TABLE IF NOT EXISTS chats (
	jid               TEXT PRIMARY KEY,
	name              TEXT    NOT NULL DEFAULT '',
	is_group          INTEGER NOT NULL DEFAULT 0,
	last_message_time INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_chats_recent ON chats(last_message_time DESC);

-- Retain contradictory evidence. A later observation can invalidate a link.
CREATE TABLE IF NOT EXISTS chat_links (
    pn TEXT NOT NULL, lid TEXT NOT NULL, PRIMARY KEY (pn, lid)
);
CREATE INDEX IF NOT EXISTS idx_links_lid ON chat_links(lid, pn);
CREATE VIEW IF NOT EXISTS verified_links AS
    SELECT a.pn, a.lid FROM chat_links a
    WHERE NOT EXISTS (SELECT 1 FROM chat_links b WHERE b.pn=a.pn AND b.lid<>a.lid)
      AND NOT EXISTS (SELECT 1 FROM chat_links b WHERE b.lid=a.lid AND b.pn<>a.pn);

CREATE TABLE IF NOT EXISTS history_bounds (
    jid TEXT PRIMARY KEY, more_on_phone INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS missing_messages (
    chat_jid TEXT NOT NULL, id TEXT NOT NULL, PRIMARY KEY (id, chat_jid)
);

-- A real contact table. other implementations has none, so its
-- search_contacts is really a chat-name search and push names are never
-- resolved.
CREATE TABLE IF NOT EXISTS contacts (
	jid           TEXT PRIMARY KEY,
	push_name     TEXT NOT NULL DEFAULT '',
	business_name TEXT NOT NULL DEFAULT '',
	full_name     TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_contacts_push ON contacts(push_name);
CREATE INDEX IF NOT EXISTS idx_contacts_full ON contacts(full_name);

CREATE TABLE IF NOT EXISTS messages (
	id              TEXT    NOT NULL,
	chat_jid        TEXT    NOT NULL,
	sender_jid      TEXT    NOT NULL DEFAULT '',
	content         TEXT    NOT NULL DEFAULT '',
	timestamp       INTEGER NOT NULL,
	is_from_me      INTEGER NOT NULL DEFAULT 0,
	msg_type        TEXT    NOT NULL DEFAULT 'text',
	quoted_id       TEXT    NOT NULL DEFAULT '',
	quoted_text     TEXT    NOT NULL DEFAULT '',
	media_type      TEXT    NOT NULL DEFAULT '',
	filename        TEXT    NOT NULL DEFAULT '',
	media_url       TEXT    NOT NULL DEFAULT '',
	media_key       BLOB,
	file_sha256     BLOB,
	file_enc_sha256 BLOB,
	file_length     INTEGER NOT NULL DEFAULT 0,
	media_path      TEXT    NOT NULL DEFAULT '',
	transcript      TEXT    NOT NULL DEFAULT '',
	deleted         INTEGER NOT NULL DEFAULT 0,
	-- When the text was last corrected, in unix milliseconds. 0 if never.
	-- Databases from before this column get it in migrate.
	edited_at       INTEGER NOT NULL DEFAULT 0,
	-- An edit arrived before the original, possibly on its other address.
	pending_edit    INTEGER NOT NULL DEFAULT 0,
	-- Who the message @-mentions, as JIDs separated by spaces. The text
	-- carries only the number WhatsApp writes after the @.
	mentions        TEXT    NOT NULL DEFAULT '',
	-- 1 for a photo, video or voice note sent to be seen once. Its attachment
	-- is never recorded, so it cannot be opened again from here.
	view_once       INTEGER NOT NULL DEFAULT 0,
	-- A poll's options, as a JSON array of names. Votes name an option by a
	-- hash of its name, so reading them needs the names.
	poll_options    TEXT    NOT NULL DEFAULT '',
	-- 1 when a PTT voice note is queued for transcription and has not yet
	-- completed or permanently failed, so restarts can resume it.
	stt_pending     INTEGER NOT NULL DEFAULT 0,

	PRIMARY KEY (chat_jid, id)
);

-- chat_jid leads the primary key so one chat's messages sit together on disk.
CREATE INDEX IF NOT EXISTS idx_messages_chat_time  ON messages(chat_jid, timestamp DESC);
CREATE INDEX IF NOT EXISTS idx_messages_time       ON messages(timestamp DESC);
CREATE INDEX IF NOT EXISTS idx_messages_sender     ON messages(sender_jid, timestamp DESC);
CREATE INDEX IF NOT EXISTS idx_messages_media_path ON messages(media_path) WHERE media_path <> '';
CREATE INDEX IF NOT EXISTS idx_messages_media_type ON messages(media_type, timestamp DESC) WHERE media_type <> '';

-- One row per person per message reacted to. An empty emoji is a reaction
-- taken back, kept so an older one redelivered by history sync cannot return.
CREATE TABLE IF NOT EXISTS reactions (
	chat_jid   TEXT    NOT NULL,
	target_id  TEXT    NOT NULL,
	sender_jid TEXT    NOT NULL,
	is_from_me INTEGER NOT NULL DEFAULT 0,
	emoji      TEXT    NOT NULL,
	sent_at_ms INTEGER NOT NULL,

	PRIMARY KEY (chat_jid, target_id, sender_jid)
);

CREATE INDEX IF NOT EXISTS idx_reactions_emoji ON reactions(emoji, chat_jid, target_id) WHERE emoji <> '';

-- One row per voter and poll, like reactions. options holds the hex SHA-256
-- of each chosen option's name, which is how WhatsApp sends a vote. An empty
-- value is a withdrawn vote, kept so an older one cannot come back.
CREATE TABLE IF NOT EXISTS poll_votes (
	chat_jid   TEXT    NOT NULL,
	poll_id    TEXT    NOT NULL,
	voter_jid  TEXT    NOT NULL,
	is_from_me INTEGER NOT NULL DEFAULT 0,
	options    TEXT    NOT NULL DEFAULT '',
	sent_at_ms INTEGER NOT NULL,

	PRIMARY KEY (chat_jid, poll_id, voter_jid)
);

` + ftsSchema

// External-content FTS5 index over message bodies, voice transcripts and
// attachment filenames. remove_diacritics 2 makes "Jose" match "José".
const ftsSchema = `
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
	content,
	transcript,
	filename,
	content       = 'messages',
	content_rowid = 'rowid',
	tokenize      = "unicode61 remove_diacritics 2"
);

CREATE TRIGGER IF NOT EXISTS messages_fts_insert AFTER INSERT ON messages BEGIN
	INSERT INTO messages_fts(rowid, content, transcript, filename)
	VALUES (new.rowid, new.content, new.transcript, new.filename);
END;

CREATE TRIGGER IF NOT EXISTS messages_fts_delete AFTER DELETE ON messages BEGIN
	INSERT INTO messages_fts(messages_fts, rowid, content, transcript, filename)
	VALUES ('delete', old.rowid, old.content, old.transcript, old.filename);
END;

CREATE TRIGGER IF NOT EXISTS messages_fts_update AFTER UPDATE OF content, transcript, filename ON messages
WHEN old.content <> new.content OR old.transcript <> new.transcript OR old.filename <> new.filename BEGIN
	INSERT INTO messages_fts(messages_fts, rowid, content, transcript, filename)
	VALUES ('delete', old.rowid, old.content, old.transcript, old.filename);
	INSERT INTO messages_fts(rowid, content, transcript, filename)
	VALUES (new.rowid, new.content, new.transcript, new.filename);
END;
`

// Created after migrate adds the columns referenced by the trigger and indexes.
const reconcileSchema = `
CREATE INDEX IF NOT EXISTS idx_messages_stt_pending ON messages(timestamp DESC)
 WHERE stt_pending = 1;

-- History may deliver a change before the original, under the peer's
-- other address. Move only placeholders, never an existing original.
-- This runs in the same statement as the upsert, before it checks the key.
CREATE VIEW IF NOT EXISTS chat_peers AS
 SELECT pn AS jid, lid AS peer FROM verified_links
 UNION ALL SELECT lid, pn FROM verified_links;

DROP TRIGGER IF EXISTS reconcile_pending;
CREATE TRIGGER reconcile_pending BEFORE INSERT ON messages
WHEN new.deleted = 0 AND new.edited_at = 0 AND new.msg_type <> ''
 AND EXISTS (SELECT 1 FROM chat_peers WHERE jid = new.chat_jid)
BEGIN
 UPDATE messages SET chat_jid = new.chat_jid, sender_jid = new.sender_jid
 WHERE chat_jid = (SELECT peer FROM chat_peers WHERE jid = new.chat_jid)
   AND id = new.id AND pending_edit = 1 AND is_from_me = new.is_from_me
   AND NOT EXISTS (SELECT 1 FROM messages WHERE chat_jid = new.chat_jid AND id = new.id);

 INSERT INTO messages (id, chat_jid, timestamp, deleted)
 SELECT new.id, new.chat_jid, m.timestamp, 1
 FROM messages m
 WHERE m.chat_jid = (SELECT peer FROM chat_peers WHERE jid = new.chat_jid)
   AND m.id = new.id AND m.deleted = 1
   AND NOT EXISTS (SELECT 1 FROM messages WHERE chat_jid = new.chat_jid AND id = new.id);

 INSERT INTO reactions (chat_jid, target_id, sender_jid, is_from_me, emoji, sent_at_ms)
 SELECT new.chat_jid, target_id,
        CASE WHEN is_from_me THEN sender_jid ELSE new.chat_jid END,
        is_from_me, emoji, sent_at_ms
 FROM reactions r
 WHERE r.chat_jid = (SELECT peer FROM chat_peers WHERE jid = new.chat_jid)
   AND r.target_id = new.id
   AND NOT EXISTS (SELECT 1 FROM messages WHERE chat_jid = r.chat_jid AND id = new.id)
 ON CONFLICT(chat_jid, target_id, sender_jid) DO UPDATE SET
   emoji = excluded.emoji, sent_at_ms = excluded.sent_at_ms
 WHERE excluded.sent_at_ms >= reactions.sent_at_ms;

 DELETE FROM reactions
 WHERE chat_jid = (SELECT peer FROM chat_peers WHERE jid = new.chat_jid)
   AND target_id = new.id
   AND NOT EXISTS (SELECT 1 FROM messages WHERE chat_jid = reactions.chat_jid AND id = new.id);

 INSERT INTO poll_votes (chat_jid, poll_id, voter_jid, is_from_me, options, sent_at_ms)
 SELECT new.chat_jid, poll_id,
        CASE WHEN is_from_me THEN voter_jid
             WHEN voter_jid = v.chat_jid THEN new.chat_jid
             ELSE voter_jid END,
        is_from_me, options, sent_at_ms
 FROM poll_votes v
 WHERE v.chat_jid = (SELECT peer FROM chat_peers WHERE jid = new.chat_jid)
   AND v.poll_id = new.id
   AND NOT EXISTS (SELECT 1 FROM messages WHERE chat_jid = v.chat_jid AND id = new.id)
 ON CONFLICT(chat_jid, poll_id, voter_jid) DO UPDATE SET
   options = excluded.options, is_from_me = excluded.is_from_me, sent_at_ms = excluded.sent_at_ms
 WHERE excluded.sent_at_ms >= poll_votes.sent_at_ms;

 DELETE FROM poll_votes
 WHERE chat_jid = (SELECT peer FROM chat_peers WHERE jid = new.chat_jid)
   AND poll_id = new.id
   AND NOT EXISTS (SELECT 1 FROM messages WHERE chat_jid = poll_votes.chat_jid AND id = new.id);
END;
`
