-- +migrate Up
-- An owner sets a member's password (accounts-flow S2): the member gets a letter naming who changed
-- it and in which team. One new ENUM member only: additive, online, idempotent.

ALTER TABLE platform_email MODIFY template ENUM('verify','invite','reset','team_request','team_approved','restore','account_deleted','operator_setup','operator_alert','join_code','join_request','join_approved','task_digest','task_due','password_set') NOT NULL;

-- +migrate Down
-- Never narrowed: widened ENUM members are never dropped by a migration.
