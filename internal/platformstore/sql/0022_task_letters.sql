-- +migrate Up
-- Task letters (lekalo board, item 2): a member's morning digest and the due-tomorrow reminder go
-- through the platform outbox. Two new ENUM members only: additive, online, idempotent.

ALTER TABLE platform_email MODIFY template ENUM('verify','invite','reset','team_request','team_approved','restore','account_deleted','operator_setup','operator_alert','join_code','join_request','join_approved','task_digest','task_due') NOT NULL;

-- +migrate Down
-- Never narrowed: widened ENUM members are never dropped by a migration.
