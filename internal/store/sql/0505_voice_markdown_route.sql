-- lekalo L: voice input (the mic in a task description or a note) spends under its own purpose,
-- chat.voice_markdown. The model must HEAR audio, so the route is seeded with Gemini Flash models on
-- OpenRouter (they accept `input_audio`); the owner can change it in admin → AI providers
-- (aiprov/purposes.go lists the purpose). No key is set here: keys live only in the panel.
--
-- INSERT IGNORE: a route the owner already set in the panel is never overwritten; IDEMPOTENT.

-- +migrate Up

INSERT IGNORE INTO ai_route (purpose, position, provider_key, model) VALUES
    ('chat.voice_markdown', 1, 'openrouter', 'google/gemini-3.8-flash'),
    ('chat.voice_markdown', 2, 'openrouter', 'google/gemini-3.1-flash-lite');

-- +migrate Down

DELETE FROM ai_route WHERE purpose = 'chat.voice_markdown';
