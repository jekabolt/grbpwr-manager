-- lekalo: the «tidy with AI» button in a library note is gone (owner, 17.12: «полностью выпили»), and
-- with it the FormatLibraryNoteMarkdown RPC and its purpose chat.note_markdown. Its route rows would
-- only show up in admin → AI providers as a job nothing runs, so they go too. Voice input
-- (chat.voice_markdown) is a different purpose and stays. Usage rows already booked under the old
-- purpose stay as history.
--
-- A plain DELETE of data: IDEMPOTENT (nothing left to delete on a second run).

-- +migrate Up

DELETE FROM ai_route WHERE purpose = 'chat.note_markdown';

-- +migrate Down

INSERT IGNORE INTO ai_route (purpose, position, provider_key, model) VALUES
    ('chat.note_markdown', 1, 'openrouter', '');
