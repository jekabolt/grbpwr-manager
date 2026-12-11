package admin

import (
	"context"
	"log/slog"

	"github.com/jekabolt/grbpwr-manager/internal/apisrv/apierr"
	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/dto"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// SetTechCardPieceCloth keyed-upserts per-piece drape overrides and echoes the card's full list.
func (s *Server) SetTechCardPieceCloth(ctx context.Context, req *pb_admin.SetTechCardPieceClothRequest) (*pb_admin.SetTechCardPieceClothResponse, error) {
	if req.GetTechCardId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "tech_card_id is required")
	}
	if len(req.GetPieces()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "pieces: name at least one piece")
	}
	in, err := dto.TechCardPieceClothWriteFromPb(int(req.GetTechCardId()), req.GetPieces(), authsrv.GetAdminUsername(ctx))
	if err != nil {
		if st, ok := apierr.Status(err); ok {
			return nil, st
		}
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	pieces, err := s.repo.TechCards().SetTechCardPieceCloth(ctx, in)
	if err != nil {
		if st, ok := apierr.Status(err); ok {
			return nil, st
		}
		slog.Default().ErrorContext(ctx, "can't set tech card piece cloth",
			slog.Int("tech_card_id", int(req.GetTechCardId())), slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't set tech card piece cloth")
	}
	return &pb_admin.SetTechCardPieceClothResponse{Pieces: dto.TechCardPieceClothToPb(pieces)}, nil
}
