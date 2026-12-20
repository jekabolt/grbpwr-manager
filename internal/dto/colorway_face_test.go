package dto

import (
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	pb_common "github.com/jekabolt/grbpwr-manager/proto/gen/common"
	pb_frontend "github.com/jekabolt/grbpwr-manager/proto/gen/frontend"
)

func TestColorwayFaceCarriers(t *testing.T) {
	if !MessageMayCarryColorwayFace((&pb_admin.GetProductionRunResponse{}).ProtoReflect().Descriptor()) {
		t.Error("GetProductionRunResponse reaches ProductionRunLine, must be a face carrier")
	}
	if !isFaceCarrier((&pb_common.ProductionRunLine{}).ProtoReflect().Descriptor()) {
		t.Error("ProductionRunLine must be a face carrier")
	}
	if isFaceCarrier((&pb_frontend.StorefrontColorway{}).ProtoReflect().Descriptor()) {
		t.Error("StorefrontColorway is filled by its builders, never by the walker")
	}
	if isFaceCarrier((&pb_common.AdminColorwayRef{}).ProtoReflect().Descriptor()) {
		t.Error("AdminColorwayRef is filled by the tech-card read, never by the walker")
	}
	if MessageMayCarryColorwayFace((&pb_admin.GetTechCardResponse{}).ProtoReflect().Descriptor()) {
		t.Error("GetTechCardResponse must not be cloned by the face interceptor")
	}
}

func TestApplyColorwayFacesOnRunLines(t *testing.T) {
	resp := &pb_admin.GetProductionRunResponse{Run: &pb_common.ProductionRun{Run: &pb_common.ProductionRunInsert{
		Lines: []*pb_common.ProductionRunLine{{ProductId: 7}, {ProductId: 9}, {ProductId: 0}},
	}}}
	ids := ColorwayFaceIDs(resp)
	if len(ids) != 2 || ids[0] != 7 || ids[1] != 9 {
		t.Fatalf("ids = %v, want [7 9]", ids)
	}
	ApplyColorwayFaces(resp, map[int]entity.ColorwayFace{7: {DisplayName: "jet black", MainHex: "#101010"}})
	lines := resp.Run.Run.Lines
	if lines[0].ColorwayDisplayName != "jet black" || lines[0].ColorwayMainHex != "#101010" {
		t.Errorf("line 7 face = %q %q", lines[0].ColorwayDisplayName, lines[0].ColorwayMainHex)
	}
	if lines[1].ColorwayDisplayName != "" || lines[2].ColorwayDisplayName != "" {
		t.Error("lines without a loaded face must stay empty")
	}
}

func TestStorefrontColorwayDisplayNameFromRow(t *testing.T) {
	cw := &entity.Colorway{}
	cw.ProductDisplay.ProductBody.ProductBodyInsert.Color = "jet black"
	cw.SKU = "SKU-1"
	if got := StorefrontColorwayFromColorway(cw, 0).GetDisplayName(); got != "jet black" {
		t.Errorf("list display_name = %q", got)
	}
	if got := StorefrontColorwayFromFull(&entity.ColorwayFull{Product: cw}, 0).GetDisplayName(); got != "jet black" {
		t.Errorf("detail display_name = %q", got)
	}
}
