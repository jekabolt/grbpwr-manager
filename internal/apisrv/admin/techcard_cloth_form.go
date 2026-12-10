package admin

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jekabolt/grbpwr-manager/internal/apisrv/apierr"
	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/dto"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// CLOTH FORM (tech_card_cloth_form, 0497) — the handler half.
//
// The browser computes the fitted shape of a garment; the server stores it and owns its freshness.
// Every server part of the input digest is computed by the store from its own tables; the client
// sends only the build (what the server does not hold) and, on save, the cloth_form_token GetTechCard
// returned with the card data it computed on — one snapshot, so an edit and its undo between two
// reads mark a shape stale, never fresh. The tokens these answers carry are state ids, not save tokens.

// GetTechCardClothForm returns the best stored shape of a card × size × fit model.
func (s *Server) GetTechCardClothForm(ctx context.Context, req *pb_admin.GetTechCardClothFormRequest) (*pb_admin.GetTechCardClothFormResponse, error) {
	in := dto.ClothFormReadFromPb(req)
	if err := entity.ValidateClothFormRead(&in); err != nil {
		return nil, clothFormError(ctx, "read", in.Slot, err)
	}
	res, err := s.repo.TechCards().GetTechCardClothForm(ctx, in)
	if err != nil {
		return nil, clothFormError(ctx, "read", in.Slot, err)
	}
	return dto.GetTechCardClothFormResponseToPb(res), nil
}

// SaveTechCardClothForm stores a computed shape (accepted as stale when the inputs moved meanwhile).
func (s *Server) SaveTechCardClothForm(ctx context.Context, req *pb_admin.SaveTechCardClothFormRequest) (*pb_admin.SaveTechCardClothFormResponse, error) {
	in := dto.ClothFormSaveFromPb(req, authsrv.GetAdminUsername(ctx))
	if _, err := entity.ValidateClothFormSave(&in); err != nil {
		return nil, clothFormError(ctx, "save", in.Slot, err)
	}
	res, err := s.repo.TechCards().SaveTechCardClothForm(ctx, in)
	if err != nil {
		return nil, clothFormError(ctx, "save", in.Slot, err)
	}
	return dto.SaveTechCardClothFormResponseToPb(res), nil
}

// clothFormError maps a domain error to a status; anything unrecognised is logged and Internal.
func clothFormError(ctx context.Context, op string, slot entity.ClothFormSlot, err error) error {
	if errors.Is(err, entity.ErrClothFormStructureMoved) {
		return apierr.FailedPrecondition(entity.NewFieldViolation("computed_on_token", "structure_moved", "",
			"the pieces or seams changed: read the card again and recompute"))
	}
	if st, ok := apierr.Status(err); ok {
		return st
	}
	slog.Default().ErrorContext(ctx, "can't "+op+" tech card cloth form",
		slog.Int("tech_card_id", slot.TechCardId), slog.Int("size_id", slot.SizeId),
		slog.Int("model_id", slot.ModelId), slog.String("err", err.Error()))
	return status.Error(codes.Internal, "can't "+op+" tech card cloth form")
}
