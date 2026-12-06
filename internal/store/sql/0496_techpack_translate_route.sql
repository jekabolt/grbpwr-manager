-- teams-guard lane 3: the tech pack's translation spends under its own purpose,
-- chat.techpack_translate, so its spend is labelled as tech-pack translation and never as email
-- translation (TranslateFields with TRANSLATE_CONTEXT_TECHPACK). Its route starts as a copy of the
-- team's email translation route (every position), so the same provider and model answer as before;
-- a team whose email translation has no route gets 0373's seed (openrouter, the env chat slug). The
-- admin → AI providers panel lists the purpose by itself (aiprov/purposes.go).
--
-- INSERT IGNORE: a route the owner already set in the panel is never overwritten; IDEMPOTENT.

-- +migrate Up

INSERT IGNORE INTO ai_route (purpose, position, provider_key, model)
SELECT 'chat.techpack_translate', position, provider_key, model
FROM ai_route
WHERE purpose = 'chat.email_translate';

INSERT IGNORE INTO ai_route (purpose, position, provider_key, model) VALUES
    ('chat.techpack_translate', 1, 'openrouter', '');

-- +migrate Down

DELETE FROM ai_route WHERE purpose = 'chat.techpack_translate';
