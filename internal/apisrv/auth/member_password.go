package auth

import (
	"context"
	"log/slog"
	"strings"
)

// MemberPasswordSet finishes an owner's SetTeamMemberPassword after the control plane committed it
// (AdminService.SetTeamMemberPassword; the admin server holds this through SetMemberPasswordHooks):
// every revoked session and the handle's legacy team #1 tokens leave the edge cache, the admin
// account cache forgets the handle, and for team #1 the tenant admins row mirrors the new hash (the
// legacy team #1 Login then stops taking the old password). A failed mirror is logged, not returned:
// the control plane already holds the new hash and every session is already gone.
func (s *Server) MemberPasswordSet(ctx context.Context, handle, hash string, sids []string, teamOne bool) {
	handle = strings.ToLower(strings.TrimSpace(handle))
	s.dropRevokedCredentials(ctx, handle, sids)
	s.InvalidateAdminAccount(handle)
	if !teamOne || s.platform.store == nil {
		return
	}
	if err := s.platformHooks().TeamOnePassword(ctx, handle, hash); err != nil {
		slog.Default().ErrorContext(ctx, "member password set: team #1 mirror failed; the control plane has the new hash",
			slog.String("err", err.Error()))
	}
}
