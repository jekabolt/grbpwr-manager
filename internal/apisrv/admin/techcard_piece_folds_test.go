package admin

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/dependency/mocks"
	"github.com/jekabolt/grbpwr-manager/internal/dto"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/rbac"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	pb_common "github.com/jekabolt/grbpwr-manager/proto/gen/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const foldHandlerKey = "01JABCDEFGHJKMNPQRSTVWXYZ0"

func foldHandlerReq() *pb_admin.UpsertTechCardPieceFoldsRequest {
	return &pb_admin.UpsertTechCardPieceFoldsRequest{TechCardId: 7, Folds: []*pb_common.TechCardPieceFold{{
		FoldKey:      foldHandlerKey,
		PieceLineKey: "PLACKET",
		Seq:          1,
		Kind:         pb_common.TechCardPieceFoldKind_TECH_CARD_PIECE_FOLD_KIND_INWARD,
		Source:       pb_common.TechCardPieceFoldSource_TECH_CARD_PIECE_FOLD_SOURCE_ACCEPTED_HINT,
		AngleDeg:     proto.Float64(42.5),
		Strength:     proto.Float64(7.25),
		Line:         []*pb_common.TechCardSeamSample{{U: 0.5, V: 0}, {U: 0.5, V: 1}},
		FlipAt:       &pb_common.TechCardSeamSample{U: 0.75, V: 0.5},
		EdgeSamples: []*pb_common.TechCardSeamSample{
			{U: 1, V: 0}, {U: 1, V: 0.25}, {U: 1, V: 0.5}, {U: 1, V: 0.75}, {U: 1, V: 1},
		},
		OffsetMm: 20,
		Stale:    true, // output-only: ignored on the way in
	}}}
}

func TestUpsertTechCardPieceFoldsPassesTheFoldAndEchoesTheList(t *testing.T) {
	repo := mocks.NewMockRepository(t)
	techCards := mocks.NewMockTechCards(t)
	repo.EXPECT().TechCards().Return(techCards)
	techCards.EXPECT().UpsertTechCardPieceFolds(mock.Anything, mock.MatchedBy(func(in entity.TechCardPieceFoldsWrite) bool {
		f := in.Folds[0]
		return in.TechCardId == 7 && in.By == "ann" && len(in.Folds) == 1 &&
			f.FoldKey == foldHandlerKey && f.Seq == 1 && f.Kind == entity.TechCardPieceFoldInward &&
			f.Source == entity.TechCardPieceFoldSourceAcceptedHint && f.OffsetMm == 20 &&
			f.AngleDeg == (sql.NullFloat64{Float64: 42.5, Valid: true}) &&
			f.Strength == (sql.NullFloat64{Float64: 7.25, Valid: true}) &&
			len(f.Line) == 2 && len(f.EdgeSamples) == 5 && f.FlipAt.U == 0.75
	})).Return([]entity.TechCardPieceFold{
		{TechCardPieceFoldInput: entity.TechCardPieceFoldInput{FoldKey: foldHandlerKey, Seq: 1,
			Kind: entity.TechCardPieceFoldInward, Source: entity.TechCardPieceFoldSourceAcceptedHint,
			AngleDeg: sql.NullFloat64{Float64: 42.5, Valid: true}, Strength: sql.NullFloat64{Float64: 7.25, Valid: true},
			Line: []entity.TechCardSeamSample{{U: 0.5, V: 0}, {U: 0.5, V: 1}}, FlipAt: entity.TechCardSeamSample{U: 0.75, V: 0.5}}, Stale: true},
		{TechCardPieceFoldInput: entity.TechCardPieceFoldInput{FoldKey: "01JABCDEFGHJKMNPQRSTVWXYZ1", Seq: 2,
			Kind: "sideways", Source: entity.TechCardPieceFoldSourceOwner}},
	}, 1, nil)

	ctx := authsrv.PutAdminUsername(fullAccessCtx(), "ann")
	resp, err := (&Server{repo: repo}).UpsertTechCardPieceFolds(ctx, foldHandlerReq())
	require.NoError(t, err)
	require.EqualValues(t, 1, resp.GetWritten())
	require.Len(t, resp.GetFolds(), 2, "the FULL list, not just the written row")
	require.True(t, resp.GetFolds()[0].GetStale())
	require.Equal(t, pb_common.TechCardPieceFoldKind_TECH_CARD_PIECE_FOLD_KIND_INWARD, resp.GetFolds()[0].GetKind())
	require.Len(t, resp.GetFolds()[0].GetLine(), 2)
	require.EqualValues(t, 0.75, resp.GetFolds()[0].GetFlipAt().GetU())
	require.NotNil(t, resp.GetFolds()[0].AngleDeg)
	require.Equal(t, 42.5, resp.GetFolds()[0].GetAngleDeg())
	require.NotNil(t, resp.GetFolds()[0].Strength)
	require.Equal(t, 7.25, resp.GetFolds()[0].GetStrength())
	require.Equal(t, pb_common.TechCardPieceFoldKind_TECH_CARD_PIECE_FOLD_KIND_UNKNOWN, resp.GetFolds()[1].GetKind(),
		"an unknown stored kind reads UNKNOWN instead of failing the read")
}

func TestUpsertTechCardPieceFoldsRefusesBeforeTheStore(t *testing.T) {
	cases := []struct {
		name  string
		edit  func(*pb_admin.UpsertTechCardPieceFoldsRequest)
		field string
	}{
		{"three points", func(r *pb_admin.UpsertTechCardPieceFoldsRequest) {
			r.Folds[0].Line = append(r.Folds[0].Line, &pb_common.TechCardSeamSample{})
		}, "folds[0].line"},
		{"three samples", func(r *pb_admin.UpsertTechCardPieceFoldsRequest) {
			r.Folds[0].EdgeSamples = r.Folds[0].EdgeSamples[:3]
		}, "folds[0].edge_samples"},
		{"no flip", func(r *pb_admin.UpsertTechCardPieceFoldsRequest) { r.Folds[0].FlipAt = nil }, "folds[0].flip_at"},
		{"unknown kind", func(r *pb_admin.UpsertTechCardPieceFoldsRequest) {
			r.Folds[0].Kind = pb_common.TechCardPieceFoldKind_TECH_CARD_PIECE_FOLD_KIND_UNKNOWN
		}, "folds[0].kind"},
		{"unknown source", func(r *pb_admin.UpsertTechCardPieceFoldsRequest) {
			r.Folds[0].Source = pb_common.TechCardPieceFoldSource_TECH_CARD_PIECE_FOLD_SOURCE_UNKNOWN
		}, "folds[0].source"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo := mocks.NewMockRepository(t) // strict: any store call fails the test
			req := foldHandlerReq()
			c.edit(req)
			_, err := (&Server{repo: repo}).UpsertTechCardPieceFolds(fullAccessCtx(), req)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			require.Contains(t, status.Convert(err).Message(), c.field)
		})
	}
	repo := mocks.NewMockRepository(t)
	_, err := (&Server{repo: repo}).UpsertTechCardPieceFolds(fullAccessCtx(), &pb_admin.UpsertTechCardPieceFoldsRequest{TechCardId: 7})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestUpsertTechCardPieceFoldsMapsStoreRefusals(t *testing.T) {
	cases := []struct {
		name string
		err  error
		code codes.Code
	}{
		{"released card", fmt.Errorf("folds: %w", entity.ErrTechCardReleased), codes.FailedPrecondition},
		{"piece not on card", entity.NewFieldViolation("folds[0].piece_line_key", "piece_not_on_card", "X", ""), codes.InvalidArgument},
		{"seq clash", entity.NewFieldViolation("folds[0].seq", "duplicate", "1", ""), codes.InvalidArgument},
		{"unexpected", errors.New("boom"), codes.Internal},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo := mocks.NewMockRepository(t)
			techCards := mocks.NewMockTechCards(t)
			repo.EXPECT().TechCards().Return(techCards)
			techCards.EXPECT().UpsertTechCardPieceFolds(mock.Anything, mock.Anything).Return(nil, 0, c.err)
			_, err := (&Server{repo: repo}).UpsertTechCardPieceFolds(fullAccessCtx(), foldHandlerReq())
			require.Equal(t, c.code, status.Code(err))
		})
	}
}

func TestDeleteTechCardPieceFolds(t *testing.T) {
	repo := mocks.NewMockRepository(t) // strict
	_, err := (&Server{repo: repo}).DeleteTechCardPieceFolds(fullAccessCtx(), &pb_admin.DeleteTechCardPieceFoldsRequest{TechCardId: 7})
	require.Equal(t, codes.InvalidArgument, status.Code(err), "no keys is refused before the store")

	techCards := mocks.NewMockTechCards(t)
	repo.EXPECT().TechCards().Return(techCards)
	techCards.EXPECT().DeleteTechCardPieceFolds(mock.Anything, 7, []string{foldHandlerKey}).
		Return([]entity.TechCardPieceFold{}, 1, nil)
	resp, err := (&Server{repo: repo}).DeleteTechCardPieceFolds(fullAccessCtx(),
		&pb_admin.DeleteTechCardPieceFoldsRequest{TechCardId: 7, FoldKeys: []string{foldHandlerKey}})
	require.NoError(t, err)
	require.EqualValues(t, 1, resp.GetDeleted())
	require.Empty(t, resp.GetFolds())
}

func TestReplaceTechCardPieceFoldsPassesBothSidesAndEchoesCounts(t *testing.T) {
	const deleteKey = "01JABCDEFGHJKMNPQRSTVWXYZ1"
	repo := mocks.NewMockRepository(t)
	techCards := mocks.NewMockTechCards(t)
	repo.EXPECT().TechCards().Return(techCards)
	techCards.EXPECT().ReplaceTechCardPieceFolds(mock.Anything, mock.MatchedBy(func(in entity.TechCardPieceFoldsReplace) bool {
		return in.TechCardId == 7 && in.By == "ann" &&
			len(in.DeleteFoldKeys) == 1 && in.DeleteFoldKeys[0] == deleteKey &&
			len(in.Folds) == 1 && in.Folds[0].FoldKey == foldHandlerKey
	})).Return([]entity.TechCardPieceFold{{TechCardPieceFoldInput: entity.TechCardPieceFoldInput{
		FoldKey: foldHandlerKey,
	}}}, 1, 1, nil)

	req := foldHandlerReq()
	ctx := authsrv.PutAdminUsername(fullAccessCtx(), "ann")
	resp, err := (&Server{repo: repo}).ReplaceTechCardPieceFolds(ctx, &pb_admin.ReplaceTechCardPieceFoldsRequest{
		TechCardId:     req.GetTechCardId(),
		DeleteFoldKeys: []string{deleteKey},
		Folds:          req.GetFolds(),
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, resp.GetWritten())
	require.EqualValues(t, 1, resp.GetDeleted())
	require.Len(t, resp.GetFolds(), 1)
}

func TestReplaceTechCardPieceFoldsRefusesEmptyAndConflictBeforeTheStore(t *testing.T) {
	cases := []struct {
		name   string
		req    *pb_admin.ReplaceTechCardPieceFoldsRequest
		field  string
		reason string
	}{
		{
			name:   "empty",
			req:    &pb_admin.ReplaceTechCardPieceFoldsRequest{TechCardId: 7},
			field:  "folds",
			reason: "empty",
		},
		{
			name: "key conflict",
			req: &pb_admin.ReplaceTechCardPieceFoldsRequest{
				TechCardId: 7, DeleteFoldKeys: []string{foldHandlerKey}, Folds: foldHandlerReq().GetFolds(),
			},
			field:  "delete_fold_keys[0]",
			reason: "conflict",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo := mocks.NewMockRepository(t) // strict: any store call fails the test
			_, err := (&Server{repo: repo}).ReplaceTechCardPieceFolds(fullAccessCtx(), c.req)
			fv := fieldOf(t, err)
			require.Equal(t, c.field, fv.GetField())
			require.Contains(t, fv.GetDescription(), c.reason)
		})
	}
}

func TestTechCardPieceFoldsRBAC(t *testing.T) {
	want, _, ok := rbac.Lookup(rbac.MethodPrefix + "UpsertTechCardSeams")
	require.True(t, ok)
	for _, m := range []string{"UpsertTechCardPieceFolds", "DeleteTechCardPieceFolds", "ReplaceTechCardPieceFolds"} {
		got, allowlisted, known := rbac.Lookup(rbac.MethodPrefix + m)
		require.True(t, known, m)
		require.False(t, allowlisted, m)
		require.Equal(t, want, got, m)
		require.Equal(t, entity.AccessWrite, got.Access, m)
	}
}

func TestPieceFoldPleatRoundTripsThroughTheDTO(t *testing.T) {
	req := foldHandlerReq()
	req.Folds[0].Kind = pb_common.TechCardPieceFoldKind_TECH_CARD_PIECE_FOLD_KIND_PLEAT

	in, err := dto.TechCardPieceFoldsWriteFromPb(7, req.GetFolds(), "ann")
	require.NoError(t, err)
	require.Equal(t, entity.TechCardPieceFoldPleat, in.Folds[0].Kind)
	require.Equal(t, "pleat", string(in.Folds[0].Kind))

	back := dto.TechCardPieceFoldsToPb([]entity.TechCardPieceFold{{TechCardPieceFoldInput: in.Folds[0]}})
	require.Equal(t, pb_common.TechCardPieceFoldKind_TECH_CARD_PIECE_FOLD_KIND_PLEAT, back[0].GetKind())
}

func TestPieceFoldPleatPassesTheHandlerValidationAndUnknownStaysRefused(t *testing.T) {
	repo := mocks.NewMockRepository(t)
	techCards := mocks.NewMockTechCards(t)
	repo.EXPECT().TechCards().Return(techCards)
	techCards.EXPECT().UpsertTechCardPieceFolds(mock.Anything, mock.MatchedBy(func(in entity.TechCardPieceFoldsWrite) bool {
		return in.Folds[0].Kind == entity.TechCardPieceFoldPleat
	})).Return([]entity.TechCardPieceFold{}, 1, nil)
	req := foldHandlerReq()
	req.Folds[0].Kind = pb_common.TechCardPieceFoldKind_TECH_CARD_PIECE_FOLD_KIND_PLEAT
	_, err := (&Server{repo: repo}).UpsertTechCardPieceFolds(fullAccessCtx(), req)
	require.NoError(t, err)

	// an enum value this build does not know is refused like UNKNOWN
	req = foldHandlerReq()
	req.Folds[0].Kind = pb_common.TechCardPieceFoldKind(99)
	_, err = (&Server{repo: mocks.NewMockRepository(t)}).UpsertTechCardPieceFolds(fullAccessCtx(), req)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Contains(t, status.Convert(err).Message(), "folds[0].kind")

	// the entity validator refuses a kind string outside the dictionary
	in, err := dto.TechCardPieceFoldsWriteFromPb(7, foldHandlerReq().GetFolds(), "ann")
	require.NoError(t, err)
	in.Folds[0].Kind = "sideways"
	require.Error(t, entity.ValidateTechCardPieceFoldsWrite(&in))
	in.Folds[0].Kind = entity.TechCardPieceFoldPleat
	require.NoError(t, entity.ValidateTechCardPieceFoldsWrite(&in))
}

func TestPieceFoldPleatSidesRoundTripAndValidate(t *testing.T) {
	cases := []struct {
		pb  pb_common.TechCardPieceFoldKind
		ent entity.TechCardPieceFoldKind
		str string
	}{
		{pb_common.TechCardPieceFoldKind_TECH_CARD_PIECE_FOLD_KIND_PLEAT_LEFT, entity.TechCardPieceFoldPleatLeft, "pleat_l"},
		{pb_common.TechCardPieceFoldKind_TECH_CARD_PIECE_FOLD_KIND_PLEAT_RIGHT, entity.TechCardPieceFoldPleatRight, "pleat_r"},
	}
	for _, c := range cases {
		t.Run(c.str, func(t *testing.T) {
			req := foldHandlerReq()
			req.Folds[0].Kind = c.pb

			in, err := dto.TechCardPieceFoldsWriteFromPb(7, req.GetFolds(), "ann")
			require.NoError(t, err)
			require.Equal(t, c.ent, in.Folds[0].Kind)
			require.Equal(t, c.str, string(in.Folds[0].Kind))
			require.NoError(t, entity.ValidateTechCardPieceFoldsWrite(&in))

			back := dto.TechCardPieceFoldsToPb([]entity.TechCardPieceFold{{TechCardPieceFoldInput: in.Folds[0]}})
			require.Equal(t, c.pb, back[0].GetKind())
		})
	}
}
