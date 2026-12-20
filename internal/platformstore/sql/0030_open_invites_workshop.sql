-- +migrate Up
-- Open member invites from before the workshop rule (accounts-flow, Codex on #183 finding 2b): a
-- new member's default grant is now the workshop zone, but an invite sent earlier still holds the old
-- default (write on every section) and a re-invite keeps it. Every open invite with the member role
-- keeps only its workshop sections; nothing is widened, the owner role is not touched, accepted and
-- revoked invites stay as they are. An owner re-grants more on the open invite (SetTeamInviteAccess).
-- Data only, idempotent (a second run keeps the same sections), ANSI_QUOTES-safe (single quotes).
-- The workshop list is the server's grantWorkshop (internal/apisrv/admin/team_members.go).

UPDATE team_invite i
SET i.permissions = (
  SELECT COALESCE(JSON_ARRAYAGG(JSON_OBJECT('section', jt.section, 'access', jt.access)), JSON_ARRAY())
  FROM JSON_TABLE(i.permissions, '$[*]' COLUMNS (
    section VARCHAR(64) PATH '$.section',
    access VARCHAR(16) PATH '$.access'
  )) AS jt
  WHERE jt.section IN ('tasks', 'files', 'content', 'models', 'fittings', 'tech_cards', 'inventory',
    'production', 'costing', 'dictionaries')
)
WHERE i.role = 'member' AND i.accepted_at IS NULL AND i.revoked_at IS NULL;

-- +migrate Down
-- Never widened back: the old default is not restored by a migration.
