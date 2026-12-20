-- +migrate Up
-- One-origin cutover: every account and workspace session must sign in again. The operator console
-- itself stays live, but a workspace session entered from it does not. Clear every old rights-change
-- marker too, so no session revoked before the cutover can be swapped after it. COALESCE preserves an
-- existing revoked_at. Data only, idempotent, and ANSI_QUOTES-safe.

UPDATE user_session
SET revoked_at = COALESCE(revoked_at, UTC_TIMESTAMP(3)), rights_revoked_at = NULL
WHERE aud <> 'console' AND (revoked_at IS NULL OR rights_revoked_at IS NOT NULL);

-- The removed member hand-off and bridged sign-in paths cannot finish with a code minted before the
-- cutover. Spending all in-flight rows of those purposes also makes an operator entry or provider
-- sign-in already in flight start again; later rows are unaffected because this migration runs once.
UPDATE email_token
SET used_at = UTC_TIMESTAMP(3)
WHERE purpose IN ('handoff', 'signin') AND used_at IS NULL;

-- +migrate Down
-- A cutover cannot restore browser sessions or one-use codes.
