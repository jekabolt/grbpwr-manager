package admin

import (
	"context"
	"testing"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/dependency/mocks"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/feature"
	"github.com/jekabolt/grbpwr-manager/internal/rbac"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// usedValuesSuper is a full-access caller (the handlers fail closed on a bare context).
func usedValuesSuper() context.Context {
	return authsrv.PutAdminAuthz(context.Background(), authsrv.AdminAuthz{Super: true})
}

func usedValuesAs(perms map[string]entity.AccessLevel) context.Context {
	return authsrv.PutAdminAuthz(context.Background(), authsrv.AdminAuthz{Perms: perms})
}

// usedValuesRig is a server whose dictionary answers both RPCs when — and only when — called: a
// refused call must never reach the store (the mock fails the test on an unexpected call).
func usedValuesRig(t *testing.T, reached bool) *Server {
	t.Helper()
	repo := mocks.NewMockRepository(t)
	if reached {
		dict := mocks.NewMockDictionary(t)
		repo.EXPECT().Dictionary().Return(dict).Maybe()
		dict.EXPECT().ListUsedValues(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]entity.UsedValue{{Value: "Zorblue", Count: 1, Key: "zorblue"}}, nil).Maybe()
		// No colourway ids: nothing to redraw, so the rig needs no revalidator.
		dict.EXPECT().RenameUsedValue(mock.Anything, mock.Anything, "zorblue", "midnight", mock.Anything).
			Return(entity.UsedValueRenameResult{Changed: 1}, nil).Maybe()
	}
	return &Server{repo: repo, revalidateSem: make(chan struct{}, 1), revalCtx: context.Background()}
}

// The rights follow the records, per group: colourway colours are products, material colours the
// tech_cards catalogue — read to list, write to rename. Missing authz fails closed; another group's
// section does not stand in; full access passes.
func TestUsedValuesRightsFollowTheRecords(t *testing.T) {
	groups := []struct {
		name    string
		pb      pb_admin.UsedValueGroup
		section string
		other   string
	}{
		{"colourway", pb_admin.UsedValueGroup_USED_VALUE_GROUP_COLORWAY_COLOUR, rbac.SectionProducts, rbac.SectionTechCards},
		{"material", pb_admin.UsedValueGroup_USED_VALUE_GROUP_MATERIAL_COLOUR, rbac.SectionTechCards, rbac.SectionProducts},
	}
	for _, g := range groups {
		cases := []struct {
			name         string
			ctx          context.Context
			list, rename bool
		}{
			{"no authz", context.Background(), false, false},
			{"no grants", usedValuesAs(map[string]entity.AccessLevel{}), false, false},
			{"dictionaries write only", usedValuesAs(map[string]entity.AccessLevel{rbac.SectionDictionaries: entity.AccessWrite}), false, false},
			{"read on the records", usedValuesAs(map[string]entity.AccessLevel{g.section: entity.AccessRead}), true, false},
			{"write on the records", usedValuesAs(map[string]entity.AccessLevel{g.section: entity.AccessWrite}), true, true},
			{"the other group's section only", usedValuesAs(map[string]entity.AccessLevel{g.other: entity.AccessWrite}), false, false},
			{"full access", usedValuesSuper(), true, true},
		}
		for _, c := range cases {
			t.Run(g.name+"/"+c.name+"/list", func(t *testing.T) {
				s := usedValuesRig(t, c.list)
				_, err := s.ListUsedValues(c.ctx, &pb_admin.ListUsedValuesRequest{Group: g.pb, Query: "zor"})
				if c.list {
					require.NoError(t, err)
				} else {
					require.Equal(t, codes.PermissionDenied, status.Code(err), "%v", err)
				}
			})
			t.Run(g.name+"/"+c.name+"/rename", func(t *testing.T) {
				s := usedValuesRig(t, c.rename)
				resp, err := s.RenameUsedValue(c.ctx, &pb_admin.RenameUsedValueRequest{Group: g.pb, From: "zorblue", To: "midnight"})
				if c.rename {
					require.NoError(t, err)
					require.Equal(t, int32(1), resp.GetChanged())
				} else {
					require.Equal(t, codes.PermissionDenied, status.Code(err), "%v", err)
				}
			})
		}
	}
}

// An unknown group is a bad request before any rights question, even for a caller with none.
func TestUsedValuesUnknownGroupIsInvalidArgument(t *testing.T) {
	s := usedValuesRig(t, false)
	_, err := s.ListUsedValues(context.Background(), &pb_admin.ListUsedValuesRequest{})
	require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
	_, err = s.RenameUsedValue(context.Background(), &pb_admin.RenameUsedValueRequest{From: "zorblue", To: "midnight"})
	require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
}

// The records' feature gates the group the way the edge gates the records' own RPCs: materials need
// the Materials feature (ListMaterials / UpdateMaterial), colourways the Products feature
// (UpdateColorway). No workspace in ctx (teams mode off) means every feature is on.
func TestUsedValuesFeatureFollowsTheRecords(t *testing.T) {
	ws := func(keys ...feature.Key) context.Context {
		return authsrv.PutWorkspace(usedValuesSuper(), authsrv.Workspace{Features: keys})
	}
	cases := []struct {
		name string
		ctx  context.Context
		pb   pb_admin.UsedValueGroup
		ok   bool
	}{
		{"material, materials on", ws(feature.Core, feature.Materials), pb_admin.UsedValueGroup_USED_VALUE_GROUP_MATERIAL_COLOUR, true},
		{"material, materials off", ws(feature.Core, feature.Products, feature.TechCards), pb_admin.UsedValueGroup_USED_VALUE_GROUP_MATERIAL_COLOUR, false},
		{"colourway, products on", ws(feature.Core, feature.Products), pb_admin.UsedValueGroup_USED_VALUE_GROUP_COLORWAY_COLOUR, true},
		{"colourway, products off", ws(feature.Core, feature.Materials), pb_admin.UsedValueGroup_USED_VALUE_GROUP_COLORWAY_COLOUR, false},
		{"no workspace", usedValuesSuper(), pb_admin.UsedValueGroup_USED_VALUE_GROUP_MATERIAL_COLOUR, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := usedValuesRig(t, c.ok)
			_, listErr := s.ListUsedValues(c.ctx, &pb_admin.ListUsedValuesRequest{Group: c.pb})
			_, renameErr := s.RenameUsedValue(c.ctx, &pb_admin.RenameUsedValueRequest{Group: c.pb, From: "zorblue", To: "midnight"})
			for _, err := range []error{listErr, renameErr} {
				if c.ok {
					require.NoError(t, err)
				} else {
					require.Equal(t, codes.PermissionDenied, status.Code(err), "%v", err)
				}
			}
		})
	}
}
