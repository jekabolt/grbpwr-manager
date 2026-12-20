package admin

import (
	"context"
	"testing"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/stretchr/testify/require"
)

// Other owners are refused on the team's creator before anything is staged; the creator themself,
// an operator and any other target pass.
func TestCreatorGuard(t *testing.T) {
	creator := platformstore.ConsoleMember{UserID: 7, Handle: "katya", Role: roleOwner, Creator: true}
	other := peopleCtx{userID: 8, owner: true}
	require.Equal(t, "PermissionDenied creator", refusal(creatorGuard(other, creator)))
	require.NoError(t, creatorGuard(peopleCtx{userID: 7, owner: true}, creator))
	require.NoError(t, creatorGuard(peopleCtx{userID: 9, w: authsrv.Workspace{Operator: true}}, creator))
	require.NoError(t, creatorGuard(other, platformstore.ConsoleMember{UserID: 6, Role: roleMember}))
	require.Equal(t, "PermissionDenied creator",
		refusal(peopleErr(context.Background(), "op", platformstore.ErrCreatorTarget)))
}
