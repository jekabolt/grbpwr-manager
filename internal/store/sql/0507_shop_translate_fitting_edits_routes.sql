-- lekalo M: every AI feature spends under its own purpose and its own route in admin → AI providers.
-- Two features still borrowed another feature's purpose, so their model was set by a row named after
-- something else:
--   * the auto-translate of shop copy (TranslateFields without a context) ran as chat.email_translate;
--     it is now chat.shop_translate ("shop translation");
--   * a fitting note turned into change-request drafts (DraftFittingEdits) ran as
--     chat.techcard_enhance; it is now chat.fitting_edits ("fitting edits").
-- Each new route starts as a copy of the route it borrowed (every position), so the same provider and
-- model answer as before; a team without that route gets 0373's seed (openrouter, the env chat slug).
--
-- INSERT IGNORE: a route the owner already set in the panel is never overwritten; IDEMPOTENT.

-- +migrate Up

INSERT IGNORE INTO ai_route (purpose, position, provider_key, model)
SELECT 'chat.shop_translate', position, provider_key, model
FROM ai_route
WHERE purpose = 'chat.email_translate';

INSERT IGNORE INTO ai_route (purpose, position, provider_key, model) VALUES
    ('chat.shop_translate', 1, 'openrouter', '');

INSERT IGNORE INTO ai_route (purpose, position, provider_key, model)
SELECT 'chat.fitting_edits', position, provider_key, model
FROM ai_route
WHERE purpose = 'chat.techcard_enhance';

INSERT IGNORE INTO ai_route (purpose, position, provider_key, model) VALUES
    ('chat.fitting_edits', 1, 'openrouter', '');

-- +migrate Down

DELETE FROM ai_route WHERE purpose IN ('chat.shop_translate', 'chat.fitting_edits');
