package admin

import (
	"context"
	"log/slog"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Tech card files in the library (0492, store/techcardfiles): after a save that can bring a card new
// media, files or pattern versions, the card's unfiled rows go into its library folders.

// SetTechCardFiles wires the filing. Nil = off: handler tests build Servers without it, so their
// strict repo mocks never meet a filing call.
func (s *Server) SetTechCardFiles(f dependency.TechCardFiles) {
	s.cardFiles = f
}

// fileTechCards files every card ref points at. It runs after the save committed and never fails
// it: an error is logged at WARN, and the next save of the card (or FileTechCardsIntoLibrary)
// repairs, since filing is idempotent.
func (s *Server) fileTechCards(ctx context.Context, ref entity.TechCardFilingRef) {
	if s.cardFiles == nil || ref == (entity.TechCardFilingRef{}) {
		return
	}
	if err := s.cardFiles.FileRelated(ctx, ref); err != nil {
		slog.Default().WarnContext(ctx, "can't file tech card files into library",
			slog.Int("tech_card_id", ref.TechCardId), slog.Int("fitting_id", ref.FittingId),
			slog.Int("sample_id", ref.SampleId), slog.Int("task_id", ref.TaskId),
			slog.Int("design_picture_id", ref.DesignPictureId), slog.String("err", err.Error()))
	}
}

// fileTechCard is fileTechCards for one card.
func (s *Server) fileTechCard(ctx context.Context, techCardID int) {
	if techCardID > 0 {
		s.fileTechCards(ctx, entity.TechCardFilingRef{TechCardId: techCardID})
	}
}

// FileTechCardsIntoLibrary files every tech card of the request's team into the library tree. A dry
// run writes nothing and answers what a real run would do. A real run that could not file some cards
// answers Internal naming how many; the cards it did file stay filed, and a second run repairs.
func (s *Server) FileTechCardsIntoLibrary(ctx context.Context, req *pb_admin.FileTechCardsIntoLibraryRequest) (*pb_admin.FileTechCardsIntoLibraryResponse, error) {
	files := s.cardFiles
	if files == nil {
		files = s.repo.TechCardFiles()
	}
	report, err := files.FileAll(ctx, req.GetDryRun())
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't file tech cards into library",
			slog.Bool("dry_run", req.GetDryRun()), slog.Int("cards_filed", report.Cards), slog.String("err", err.Error()))
		return nil, status.Errorf(codes.Internal, "can't file tech cards: %v", err)
	}
	out := &pb_admin.FileTechCardsIntoLibraryResponse{
		Cards:            int32(report.Cards),
		FoldersCreated:   int32(report.FoldersCreated),
		MediaFiled:       int32(report.MediaFiled),
		FilesFiled:       int32(report.FilesFiled),
		PatternsMirrored: int32(report.PatternsMirrored),
		Collections:      make([]*pb_admin.FileTechCardsCollectionLine, 0, len(report.Collections)),
	}
	for _, c := range report.Collections {
		out.Collections = append(out.Collections, &pb_admin.FileTechCardsCollectionLine{
			Collection:       c.Collection,
			Cards:            int32(c.Cards),
			FoldersCreated:   int32(c.FoldersCreated),
			MediaFiled:       int32(c.MediaFiled),
			FilesFiled:       int32(c.FilesFiled),
			PatternsMirrored: int32(c.PatternsMirrored),
		})
	}
	return out, nil
}
