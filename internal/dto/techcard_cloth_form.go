package dto

import (
	"slices"
	"sort"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	pb_decimal "google.golang.org/genproto/googleapis/type/decimal"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// CLOTH FORM (tech_card_cloth_form, 0497) — wire ↔ domain. Validation is entity's
// (ValidateClothFormRead / ValidateClothFormSave), run again by the store.

// ClothFormBuildFromPb maps the client's build description; nil is an empty build (the entity check
// then reports the missing solver_version on its field).
func ClothFormBuildFromPb(b *pb_admin.TechCardClothFormBuild) entity.ClothFormBuild {
	if b == nil {
		return entity.ClothFormBuild{}
	}
	out := entity.ClothFormBuild{
		SolverVersion: b.GetSolverVersion(),
		Mesher:        b.GetMesher(),
		SceneBuilder:  b.GetSceneBuilder(),
		Body:          b.GetBody(),
	}
	if len(b.GetFabricByPanel()) > 0 {
		out.FabricByPanel = make(map[string]string, len(b.GetFabricByPanel()))
		for k, v := range b.GetFabricByPanel() {
			out.FabricByPanel[k] = v
		}
	}
	return out
}

// ClothFormBuildToPb is the inverse of ClothFormBuildFromPb.
func ClothFormBuildToPb(b entity.ClothFormBuild) *pb_admin.TechCardClothFormBuild {
	out := &pb_admin.TechCardClothFormBuild{
		SolverVersion: b.SolverVersion,
		Mesher:        b.Mesher,
		SceneBuilder:  b.SceneBuilder,
		Body:          b.Body,
	}
	if len(b.FabricByPanel) > 0 {
		out.FabricByPanel = make(map[string]string, len(b.FabricByPanel))
		for k, v := range b.FabricByPanel {
			out.FabricByPanel[k] = v
		}
	}
	return out
}

// ClothFormReadFromPb maps a read request.
func ClothFormReadFromPb(req *pb_admin.GetTechCardClothFormRequest) entity.ClothFormRead {
	return entity.ClothFormRead{
		Slot: entity.ClothFormSlot{
			TechCardId: int(req.GetTechCardId()), SizeId: int(req.GetSizeId()), ModelId: int(req.GetModelId()),
		},
		Build: ClothFormBuildFromPb(req.GetBuild()),
	}
}

// ClothFormSaveFromPb maps a save request; by is the admin username.
func ClothFormSaveFromPb(req *pb_admin.SaveTechCardClothFormRequest, by string) entity.ClothFormSave {
	f := req.GetForm()
	payload := entity.ClothFormPayload{
		FormatVersion: int(f.GetFormatVersion()),
		VertexCount:   int(f.GetVertexCount()),
		TriangleCount: int(f.GetTriangleCount()),
		Positions:     f.GetPositions(),
		Flat:          f.GetFlat(),
		Triangles:     f.GetTriangles(),
		Settle:        ClothFormSettleFromPb(f.GetSettle()),
	}
	for _, p := range f.GetPanels() {
		payload.Panels = append(payload.Panels, entity.ClothFormPanel{
			Id: p.GetId(), VertexStart: int(p.GetVertexStart()), VertexCount: int(p.GetVertexCount()),
		})
	}
	return entity.ClothFormSave{
		Slot: entity.ClothFormSlot{
			TechCardId: int(req.GetTechCardId()), SizeId: int(req.GetSizeId()), ModelId: int(req.GetModelId()),
		},
		Build:           ClothFormBuildFromPb(req.GetBuild()),
		ComputedOnToken: req.GetComputedOnToken(),
		Form:            payload,
		By:              by,
	}
}

// ClothFormMannequinToPb is the fit model GetTechCard answers with beside the save token; nil for the
// default mannequin, which is a client constant.
func ClothFormMannequinToPb(m entity.ClothFormMannequinSource) *pb_admin.TechCardClothFormMannequin {
	if m.ModelId <= 0 {
		return nil
	}
	meas := make(map[string]int32, len(m.Measurements))
	for k, v := range m.Measurements {
		meas[k] = int32(v)
	}
	return &pb_admin.TechCardClothFormMannequin{ModelId: int32(m.ModelId), Gender: m.Gender,
		MeasurementsMm: meas, PoseSchema: int32(m.PoseSchema), PoseSha256: m.PoseSHA256}
}

// ClothFormInputsToPb maps the hashed inputs the card does not carry, in key order; nil without a token
// (no slot asked). The values are the hashed strings verbatim, so the client drapes on what was hashed.
func ClothFormInputsToPb(in entity.ClothFormCardInput) *pb_admin.TechCardClothFormInputs {
	if in.Token == "" {
		return nil
	}
	dec := func(v string) *pb_decimal.Decimal {
		if v == "" {
			return nil
		}
		return &pb_decimal.Decimal{Value: v}
	}
	out := &pb_admin.TechCardClothFormInputs{}
	keys := make([]string, 0, len(in.FusingWidthMm))
	for k := range in.FusingWidthMm {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out.FusingWidths = append(out.FusingWidths,
			&pb_admin.TechCardClothFormFusingWidth{PieceLineKey: k, WidthMm: dec(in.FusingWidthMm[k])})
	}
	fabric := slices.Clone(in.Fabric)
	sort.SliceStable(fabric, func(i, j int) bool { return fabric[i].LineKey < fabric[j].LineKey })
	for _, f := range fabric {
		weight, direction, shrinkage := f.Catalogue()
		out.Fabric = append(out.Fabric, &pb_admin.TechCardClothFormFabric{
			BomLineKey: f.LineKey, WeightGsm: dec(weight), FabricDirection: direction, ShrinkagePct: dec(shrinkage)})
	}
	return out
}

// ClothFormStateToPb maps the state; an unknown value is UNKNOWN, never a guess.
func ClothFormStateToPb(s entity.ClothFormState) pb_admin.TechCardClothFormState {
	switch s {
	case entity.ClothFormStateNone:
		return pb_admin.TechCardClothFormState_TECH_CARD_CLOTH_FORM_STATE_NONE
	case entity.ClothFormStateFresh:
		return pb_admin.TechCardClothFormState_TECH_CARD_CLOTH_FORM_STATE_FRESH
	case entity.ClothFormStateStale:
		return pb_admin.TechCardClothFormState_TECH_CARD_CLOTH_FORM_STATE_STALE
	}
	return pb_admin.TechCardClothFormState_TECH_CARD_CLOTH_FORM_STATE_UNKNOWN
}

func clothFormReasonsToPb(parts []entity.ClothFormPart) []string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, string(p))
	}
	return out
}

var clothFormSettleReasonToPb = map[entity.ClothFormSettleReason]pb_admin.TechCardClothFormSettleReason{
	entity.ClothFormSettleRest:      pb_admin.TechCardClothFormSettleReason_TECH_CARD_CLOTH_FORM_SETTLE_REASON_REST,
	entity.ClothFormSettleStepLimit: pb_admin.TechCardClothFormSettleReason_TECH_CARD_CLOTH_FORM_SETTLE_REASON_STEP_LIMIT,
	entity.ClothFormSettleFixed:     pb_admin.TechCardClothFormSettleReason_TECH_CARD_CLOTH_FORM_SETTLE_REASON_FIXED,
}

// ClothFormSettleFromPb maps how a shape was obtained; an unknown or missing reason maps to "" and is
// refused by entity.ValidateClothFormSettle.
func ClothFormSettleFromPb(st *pb_admin.TechCardClothFormSettle) entity.ClothFormSettle {
	out := entity.ClothFormSettle{
		ThresholdMm: st.GetThresholdMm(), WindowSteps: int(st.GetWindowSteps()),
		Steps: int(st.GetSteps()), ResidualMm: st.GetResidualMm(),
	}
	for r, v := range clothFormSettleReasonToPb {
		if v == st.GetReason() {
			out.Reason = r
		}
	}
	return out
}

// ClothFormSettleToPb maps how a stored shape was obtained.
func ClothFormSettleToPb(st entity.ClothFormSettle) *pb_admin.TechCardClothFormSettle {
	return &pb_admin.TechCardClothFormSettle{
		Reason:      clothFormSettleReasonToPb[st.Reason], // unknown → UNKNOWN (0), never a guess
		ThresholdMm: st.ThresholdMm,
		WindowSteps: uint32(st.WindowSteps),
		Steps:       uint32(st.Steps),
		ResidualMm:  st.ResidualMm,
	}
}

// ClothFormPayloadToPb maps a stored shape (bytes included when the store loaded them).
func ClothFormPayloadToPb(p entity.ClothFormPayload) *pb_admin.TechCardClothForm {
	out := &pb_admin.TechCardClothForm{
		FormatVersion: int32(p.FormatVersion),
		VertexCount:   int32(p.VertexCount),
		TriangleCount: int32(p.TriangleCount),
		Positions:     p.Positions,
		Flat:          p.Flat,
		Triangles:     p.Triangles,
		Settle:        ClothFormSettleToPb(p.Settle),
	}
	for _, pn := range p.Panels {
		out.Panels = append(out.Panels, &pb_admin.TechCardClothFormPanel{
			Id: pn.Id, VertexStart: int32(pn.VertexStart), VertexCount: int32(pn.VertexCount),
		})
	}
	return out
}

// GetTechCardClothFormResponseToPb maps a read answer.
func GetTechCardClothFormResponseToPb(r entity.ClothFormResult) *pb_admin.GetTechCardClothFormResponse {
	out := &pb_admin.GetTechCardClothFormResponse{
		State:        ClothFormStateToPb(r.State),
		CurrentToken: r.CurrentToken,
		FormToken:    r.FormToken,
		StaleReasons: clothFormReasonsToPb(r.StaleReasons),
	}
	if r.Form != nil {
		out.Form = ClothFormPayloadToPb(r.Form.Form)
		out.FormBuild = ClothFormBuildToPb(r.Form.Build)
		out.SavedAt = timestamppb.New(r.Form.SavedAt)
		out.SavedBy = r.Form.SavedBy
	}
	return out
}

// SaveTechCardClothFormResponseToPb maps a save answer.
func SaveTechCardClothFormResponseToPb(r entity.ClothFormResult) *pb_admin.SaveTechCardClothFormResponse {
	out := &pb_admin.SaveTechCardClothFormResponse{
		State:        ClothFormStateToPb(r.State),
		CurrentToken: r.CurrentToken,
		FormToken:    r.FormToken,
		StaleReasons: clothFormReasonsToPb(r.StaleReasons),
		KeptExisting: r.KeptExisting,
	}
	if r.Form != nil {
		out.SavedAt = timestamppb.New(r.Form.SavedAt)
		out.Settle = ClothFormSettleToPb(r.Form.Form.Settle)
	}
	return out
}
