package admin

import (
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/dependency/mocks"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/rbac"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func clothFormToken(slot entity.ClothFormSlot) string {
	h := strings.Repeat("a", 32)
	return entity.ClothFormDigest{Structure: h, Pattern: h, Seams: h, Folds: h, Fabric: h, Mannequin: h}.Token(slot)
}

func clothFormSaveReq() *pb_admin.SaveTechCardClothFormRequest {
	f32 := func(vals ...float32) []byte {
		b := make([]byte, 4*len(vals))
		for i, v := range vals {
			binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(v))
		}
		return b
	}
	tri := make([]byte, 12)
	binary.LittleEndian.PutUint32(tri[4:], 1)
	binary.LittleEndian.PutUint32(tri[8:], 2)
	return &pb_admin.SaveTechCardClothFormRequest{
		TechCardId: 7, SizeId: 2, ModelId: 0,
		Build:           &pb_admin.TechCardClothFormBuild{SolverVersion: "solver-1", FabricByPanel: map[string]string{"BP": "cotton"}},
		ComputedOnToken: clothFormToken(entity.ClothFormSlot{TechCardId: 7, SizeId: 2}),
		Form: &pb_admin.TechCardClothForm{
			FormatVersion: 1, VertexCount: 3, TriangleCount: 1,
			Positions: f32(0, 1, 0, 0.5, 1, 0, 0.5, 1.5, 0),
			Flat:      f32(0, 0, 0.5, 0, 0.5, 0.5),
			Triangles: tri,
			Panels:    []*pb_admin.TechCardClothFormPanel{{Id: "BP", VertexStart: 0, VertexCount: 3}},
			Settle: &pb_admin.TechCardClothFormSettle{
				Reason:      pb_admin.TechCardClothFormSettleReason_TECH_CARD_CLOTH_FORM_SETTLE_REASON_REST,
				ThresholdMm: 0.5, WindowSteps: 12, Steps: 340, ResidualMm: 0.31,
			},
		},
	}
}

// The save reaches the store converted and stamped with the caller; the answer carries the state.
func TestSaveTechCardClothFormPassesTheShape(t *testing.T) {
	repo := mocks.NewMockRepository(t)
	techCards := mocks.NewMockTechCards(t)
	repo.EXPECT().TechCards().Return(techCards)
	saved := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	techCards.EXPECT().SaveTechCardClothForm(mock.Anything, mock.MatchedBy(func(in entity.ClothFormSave) bool {
		return in.Slot == entity.ClothFormSlot{TechCardId: 7, SizeId: 2} && in.By == "ann" &&
			in.Build.SolverVersion == "solver-1" && in.Build.FabricByPanel["BP"] == "cotton" &&
			in.Form.VertexCount == 3 && len(in.Form.Positions) == 36 && len(in.Form.Panels) == 1 &&
			in.Form.Settle == entity.ClothFormSettle{Reason: entity.ClothFormSettleRest, ThresholdMm: 0.5, WindowSteps: 12, Steps: 340, ResidualMm: 0.31}
	})).Return(entity.ClothFormResult{
		State: entity.ClothFormStateStale, CurrentToken: "cur", FormToken: "old",
		StaleReasons: []entity.ClothFormPart{entity.ClothFormPartPattern},
		KeptExisting: true,
		Form: &entity.ClothFormRecord{SavedAt: saved, Form: entity.ClothFormPayload{
			Settle: entity.ClothFormSettle{Reason: entity.ClothFormSettleRest, ThresholdMm: 0.25, WindowSteps: 12, Steps: 900, ResidualMm: 0.1},
		}},
	}, nil)

	ctx := authsrv.PutAdminUsername(fullAccessCtx(), "ann")
	resp, err := (&Server{repo: repo}).SaveTechCardClothForm(ctx, clothFormSaveReq())
	require.NoError(t, err)
	require.Equal(t, pb_admin.TechCardClothFormState_TECH_CARD_CLOTH_FORM_STATE_STALE, resp.GetState())
	require.Equal(t, []string{"pattern"}, resp.GetStaleReasons())
	require.Equal(t, "cur", resp.GetCurrentToken())
	require.True(t, resp.GetSavedAt().AsTime().Equal(saved))
	// The kept shape settled better: the answer says so and describes the stored one.
	require.True(t, resp.GetKeptExisting())
	require.Equal(t, pb_admin.TechCardClothFormSettleReason_TECH_CARD_CLOTH_FORM_SETTLE_REASON_REST, resp.GetSettle().GetReason())
	require.Equal(t, 0.25, resp.GetSettle().GetThresholdMm())
	require.Equal(t, uint32(900), resp.GetSettle().GetSteps())
}

// A malformed save is refused before the store, with the field named.
func TestSaveTechCardClothFormRefusesBeforeTheStore(t *testing.T) {
	cases := map[string]func(r *pb_admin.SaveTechCardClothFormRequest){
		"no build":       func(r *pb_admin.SaveTechCardClothFormRequest) { r.Build = nil },
		"no token":       func(r *pb_admin.SaveTechCardClothFormRequest) { r.ComputedOnToken = "" },
		"other slot":     func(r *pb_admin.SaveTechCardClothFormRequest) { r.ModelId = 4 },
		"short bytes":    func(r *pb_admin.SaveTechCardClothFormRequest) { r.Form.Positions = r.Form.Positions[:30] },
		"no size":        func(r *pb_admin.SaveTechCardClothFormRequest) { r.SizeId = 0 },
		"missing a form": func(r *pb_admin.SaveTechCardClothFormRequest) { r.Form = nil },
		"no settle":      func(r *pb_admin.SaveTechCardClothFormRequest) { r.Form.Settle = nil },
		"fixed with a threshold": func(r *pb_admin.SaveTechCardClothFormRequest) {
			r.Form.Settle.Reason = pb_admin.TechCardClothFormSettleReason_TECH_CARD_CLOTH_FORM_SETTLE_REASON_FIXED
		},
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			repo := mocks.NewMockRepository(t) // strict: any store call fails the test
			req := clothFormSaveReq()
			edit(req)
			_, err := (&Server{repo: repo}).SaveTechCardClothForm(fullAccessCtx(), req)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
		})
	}
}

func TestSaveTechCardClothFormMapsStoreRefusals(t *testing.T) {
	cases := []struct {
		name string
		err  error
		code codes.Code
	}{
		{"structure moved", fmt.Errorf("x: %w", entity.ErrClothFormStructureMoved), codes.FailedPrecondition},
		{"no card", fmt.Errorf("tech card 7: %w", sql.ErrNoRows), codes.NotFound},
		{"no model", entity.NewFieldViolation("model_id", "model_not_found", "", ""), codes.InvalidArgument},
		{"unexpected", errors.New("boom"), codes.Internal},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo := mocks.NewMockRepository(t)
			techCards := mocks.NewMockTechCards(t)
			repo.EXPECT().TechCards().Return(techCards)
			techCards.EXPECT().SaveTechCardClothForm(mock.Anything, mock.Anything).Return(entity.ClothFormResult{}, c.err)
			_, err := (&Server{repo: repo}).SaveTechCardClothForm(fullAccessCtx(), clothFormSaveReq())
			require.Equal(t, c.code, status.Code(err))
			if c.code == codes.FailedPrecondition {
				var field string
				for _, d := range status.Convert(err).Details() {
					if br, ok := d.(*errdetails.BadRequest); ok && len(br.GetFieldViolations()) > 0 {
						field = br.GetFieldViolations()[0].GetField()
					}
				}
				require.Equal(t, "computed_on_token", field)
			}
		})
	}
}

// The read returns the shape with its bytes and build; none returns no form.
func TestGetTechCardClothForm(t *testing.T) {
	repo := mocks.NewMockRepository(t)
	techCards := mocks.NewMockTechCards(t)
	repo.EXPECT().TechCards().Return(techCards).Twice()
	techCards.EXPECT().GetTechCardClothForm(mock.Anything, mock.MatchedBy(func(in entity.ClothFormRead) bool {
		return in.Slot.ModelId == 3
	})).Return(entity.ClothFormResult{
		State: entity.ClothFormStateFresh, CurrentToken: "cur", FormToken: "cur",
		Form: &entity.ClothFormRecord{
			Build:   entity.ClothFormBuild{SolverVersion: "solver-1"},
			Form:    entity.ClothFormPayload{FormatVersion: 1, VertexCount: 3, Positions: make([]byte, 36), Panels: []entity.ClothFormPanel{{Id: "BP", VertexCount: 3}}},
			SavedBy: "ann",
		},
	}, nil).Once()
	techCards.EXPECT().GetTechCardClothForm(mock.Anything, mock.Anything).
		Return(entity.ClothFormResult{State: entity.ClothFormStateNone, CurrentToken: "cur"}, nil).Once()

	req := &pb_admin.GetTechCardClothFormRequest{TechCardId: 7, SizeId: 2, ModelId: 3, Build: &pb_admin.TechCardClothFormBuild{SolverVersion: "solver-1"}}
	resp, err := (&Server{repo: repo}).GetTechCardClothForm(fullAccessCtx(), req)
	require.NoError(t, err)
	require.Equal(t, pb_admin.TechCardClothFormState_TECH_CARD_CLOTH_FORM_STATE_FRESH, resp.GetState())
	require.Len(t, resp.GetForm().GetPositions(), 36)
	require.Equal(t, "solver-1", resp.GetFormBuild().GetSolverVersion())
	require.Equal(t, "ann", resp.GetSavedBy())

	req.ModelId = 0
	resp, err = (&Server{repo: repo}).GetTechCardClothForm(fullAccessCtx(), req)
	require.NoError(t, err)
	require.Equal(t, pb_admin.TechCardClothFormState_TECH_CARD_CLOTH_FORM_STATE_NONE, resp.GetState())
	require.Nil(t, resp.GetForm())
	require.Equal(t, "cur", resp.GetCurrentToken())

	strict := mocks.NewMockRepository(t)
	_, err = (&Server{repo: strict}).GetTechCardClothForm(fullAccessCtx(), &pb_admin.GetTechCardClothFormRequest{TechCardId: 7, SizeId: 2})
	require.Equal(t, codes.InvalidArgument, status.Code(err), "no solver_version is refused before the store")
}

// GetTechCard with a cloth-form slot reads the card, the save token and the fit model in one store
// call (one snapshot); a size outside the range is InvalidArgument on size_id; without a slot nothing
// changes.
func TestGetTechCardReturnsTheClothFormTokenWithTheCard(t *testing.T) {
	slot := entity.ClothFormSlot{TechCardId: 7, SizeId: 2, ModelId: 3}
	t.Run("token in the same answer", func(t *testing.T) {
		repo := mocks.NewMockRepository(t)
		cards := mocks.NewMockTechCards(t)
		accounting := mocks.NewMockAccounting(t)
		repo.EXPECT().TechCards().Return(cards)
		repo.EXPECT().Accounting().Return(accounting).Maybe()
		accounting.EXPECT().GetVatRatesFor(mock.Anything, mock.Anything).Return(nil, nil).Maybe()
		cards.EXPECT().GetCostingFxRatesToBase(mock.Anything).Return(nil, nil).Maybe()
		// Strict mock: GetTechCardByIdConsistent is not expected — the card comes with the token.
		cards.EXPECT().GetTechCardWithClothFormInput(mock.Anything, 7, slot).
			Return(&entity.TechCard{Id: 7}, entity.ClothFormCardInput{Token: clothFormToken(slot),
				Mannequin: entity.ClothFormMannequinSource{ModelId: 3, Gender: "female",
					Measurements: map[string]int{"chest": 880}, PoseSchema: 2, PoseSHA256: "ab"},
				FusingWidthMm: map[string]string{"P2": "10.00", "P1": "12.00"},
				Fabric: []entity.ClothFormFabricSource{
					{LineKey: "L2", MaterialId: 5, Physics: []string{"", "", "", "", ""}},
					{LineKey: "L1", MaterialId: 4, Physics: []string{"300.00", "any", "320.00", "lengthwise", "2.50"}},
				}}, nil).Once()
		resp, err := (&Server{repo: repo}).GetTechCard(fullAccessCtx(),
			&pb_admin.GetTechCardRequest{Id: 7, ClothFormSizeId: 2, ClothFormModelId: 3})
		require.NoError(t, err)
		require.Equal(t, clothFormToken(slot), resp.GetClothFormToken())
		require.EqualValues(t, 7, resp.GetTechCard().GetId())
		m := resp.GetClothFormMannequin()
		require.EqualValues(t, 3, m.GetModelId())
		require.Equal(t, "female", m.GetGender())
		require.Equal(t, map[string]int32{"chest": 880}, m.GetMeasurementsMm())
		require.EqualValues(t, 2, m.GetPoseSchema())
		require.Equal(t, "ab", m.GetPoseSha256())
		// The hashed values the card does not carry, verbatim and in key order; unknown stays unset.
		in := resp.GetClothFormInputs()
		require.Len(t, in.GetFusingWidths(), 2)
		require.Equal(t, "P1", in.GetFusingWidths()[0].GetPieceLineKey())
		require.Equal(t, "12.00", in.GetFusingWidths()[0].GetWidthMm().GetValue())
		require.Equal(t, "10.00", in.GetFusingWidths()[1].GetWidthMm().GetValue())
		require.Len(t, in.GetFabric(), 2)
		f := in.GetFabric()[0]
		require.Equal(t, "L1", f.GetBomLineKey())
		require.Equal(t, "320.00", f.GetWeightGsm().GetValue(), "the catalogue weight, not the line's own")
		require.Equal(t, "lengthwise", f.GetFabricDirection())
		require.Equal(t, "2.50", f.GetShrinkagePct().GetValue())
		require.Nil(t, in.GetFabric()[1].GetWeightGsm())
	})
	t.Run("size outside the range", func(t *testing.T) {
		repo := mocks.NewMockRepository(t)
		cards := mocks.NewMockTechCards(t)
		repo.EXPECT().TechCards().Return(cards)
		cards.EXPECT().GetTechCardWithClothFormInput(mock.Anything, 7, slot).Return(nil, entity.ClothFormCardInput{},
			fmt.Errorf("read: %w", entity.NewFieldViolation("size_id", "size_not_in_range", "", ""))).Once()
		_, err := (&Server{repo: repo}).GetTechCard(fullAccessCtx(),
			&pb_admin.GetTechCardRequest{Id: 7, ClothFormSizeId: 2, ClothFormModelId: 3})
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		var reason string
		for _, d := range status.Convert(err).Details() {
			if br, ok := d.(*errdetails.BadRequest); ok && len(br.GetFieldViolations()) > 0 {
				reason = br.GetFieldViolations()[0].GetField() + ":" + br.GetFieldViolations()[0].GetDescription()
			}
		}
		require.Contains(t, reason, "size_id")
	})
	t.Run("missing card stays NotFound", func(t *testing.T) {
		repo := mocks.NewMockRepository(t)
		cards := mocks.NewMockTechCards(t)
		repo.EXPECT().TechCards().Return(cards)
		cards.EXPECT().GetTechCardWithClothFormInput(mock.Anything, 7, slot).Return(nil, entity.ClothFormCardInput{},
			fmt.Errorf("read: %w", sql.ErrNoRows)).Once()
		_, err := (&Server{repo: repo}).GetTechCard(fullAccessCtx(),
			&pb_admin.GetTechCardRequest{Id: 7, ClothFormSizeId: 2, ClothFormModelId: 3})
		require.Equal(t, codes.NotFound, status.Code(err))
	})
	t.Run("a model without a size is refused before the store", func(t *testing.T) {
		repo := mocks.NewMockRepository(t)
		repo.EXPECT().TechCards().Return(mocks.NewMockTechCards(t)).Maybe()
		_, err := (&Server{repo: repo}).GetTechCard(fullAccessCtx(), &pb_admin.GetTechCardRequest{Id: 7, ClothFormModelId: 3})
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	})
}

// Reading a shape is card reading; saving it is the seams' write right.
func TestClothFormRPCRights(t *testing.T) {
	seams, _, ok := rbac.Lookup(rbac.MethodPrefix + "UpsertTechCardSeams")
	require.True(t, ok)
	save, allowlisted, known := rbac.Lookup(rbac.MethodPrefix + "SaveTechCardClothForm")
	require.True(t, known)
	require.False(t, allowlisted)
	require.Equal(t, seams, save)
	read, _, known := rbac.Lookup(rbac.MethodPrefix + "GetTechCardClothForm")
	require.True(t, known)
	card, _, _ := rbac.Lookup(rbac.MethodPrefix + "GetTechCard")
	require.Equal(t, card, read)
}
