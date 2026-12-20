package admin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	mocks "github.com/jekabolt/grbpwr-manager/internal/dependency/mocks"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/feature"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestLeaveTeamFailsClosed (Codex #182 no. 4): a leave whose admins row could not be disabled is an
// error, not a success with a log line — a team #1 token without a session is checked against that
// row only.
func TestLeaveTeamFailsClosed(t *testing.T) {
	st := membersStore(t)
	cfg := platformstore.Config{BaseDomain: "beta.lekalo.studio", TokenPepper: strings.Repeat("p", 32)}
	adm := mocks.NewMockAdmin(t)
	repo := mocks.NewMockRepository(t)
	repo.EXPECT().Admin().Return(adm).Maybe()
	s := &Server{repo: repo}
	s.SetPlatform(st, cfg)
	var credsDropped, authDropped []string
	s.SetCredentialsInvalidator(func(h string) { credsDropped = append(credsDropped, h) })
	s.SetAdminAuthInvalidator(func(h string) { authDropped = append(authDropped, h) })

	acme := tenant.Team{ID: 2, Slug: "acme", Name: "Acme", DBName: "lk_t_acme0001", Status: tenant.StatusActive}
	ctx := authsrv.PutAdminUsername(context.Background(), "bob")
	ctx = authsrv.PutWorkspace(ctx, authsrv.Workspace{Team: acme, Role: "member", UserID: 102, Features: []feature.Key{feature.Products}})
	bob := tenant.With(ctx, acme)
	msg := func(err error) string { return status.Code(err).String() + " " + status.Convert(err).Message() }
	members := func() int {
		var n int
		require.NoError(t, st.DB().Get(&n, `SELECT COUNT(*) FROM team_member WHERE team_id = 2 AND user_id = 102 AND status = 'active'`))
		return n
	}

	// The mirror write fails: the call fails, though the membership is already gone.
	adm.EXPECT().GetAdminByUsername(mock.Anything, "bob").Return(&entity.Admin{Username: "bob"}, nil).Once()
	adm.EXPECT().SetAccountDisabled(mock.Anything, "bob", true).Return(errors.New("team db down")).Once()
	_, err := s.LeaveTeam(bob, &pb_admin.LeaveTeamRequest{})
	require.Equal(t, "Internal internal error", msg(err))
	require.Zero(t, members())
	// As a removal (Codex on #183, finding 8): the old generation and the auth cache are dropped on
	// this instance even though the row write failed, so the old token is refused here at once.
	require.Equal(t, []string{"bob"}, credsDropped)
	require.Equal(t, []string{"bob"}, authDropped)
}

// TestLeaveTeamTryAgain: LeaveTeam runs in changeMember's shared victim retry (inTxRetry, #184); a
// victim three times over comes back as ErrTryAgain wrapped round the last deadlock, and the leave
// answers it as Aborted try_again (the same request may go again), never as a 500.
func TestLeaveTeamTryAgain(t *testing.T) {
	victim := fmt.Errorf("%w: %w", platformstore.ErrTryAgain, errors.New("Error 1213: Deadlock found"))
	err := peopleErr(context.Background(), "leave team", fmt.Errorf("platformstore: leave: %w", victim))
	require.Equal(t, codes.Aborted, status.Code(err))
	require.Equal(t, "try_again", status.Convert(err).Message())
}
