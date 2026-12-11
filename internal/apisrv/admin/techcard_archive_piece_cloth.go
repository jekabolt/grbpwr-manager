package admin

import (
	"fmt"
	"strings"

	"github.com/jekabolt/grbpwr-manager/internal/dto"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/techcardarchive"
	pb_common "github.com/jekabolt/grbpwr-manager/proto/gen/common"
)

// resolvePieceCloth validates independent rows so one hand-edited archive row cannot refuse the card.
func (r *tcimpResolver) resolvePieceCloth() {
	rows := r.out.Card.GetPieceCloth()
	pieces := make(map[string]bool, len(r.out.Insert.GetPieces()))
	for _, p := range r.out.Insert.GetPieces() {
		pieces[strings.ToUpper(strings.TrimSpace(p.GetLineKey()))] = true
	}
	seen := map[string]bool{}
	var plan []entity.TechCardPieceClothInput
	var imported, skipped int
	drop := func(ref, detail string) {
		skipped++
		r.hole(techcardarchive.EntityPieceCloth, ref, techcardarchive.StatusSkipped,
			techcardarchive.ReasonArchiveRowInvalid, detail)
	}
	for i, row := range rows {
		ref := fmt.Sprintf("pieceCloth[%d]", i)
		if row != nil && strings.TrimSpace(row.GetPieceLineKey()) != "" {
			ref = "piece_line_key=" + strings.TrimSpace(row.GetPieceLineKey())
		}
		if len(plan) >= entity.TechCardPieceClothMaxRowsPerCall {
			drop(ref, fmt.Sprintf("a request carries at most %d piece cloth rows", entity.TechCardPieceClothMaxRowsPerCall))
			continue
		}
		in, err := dto.TechCardPieceClothWriteFromPb(1, []*pb_common.TechCardPieceCloth{row}, "archive")
		if err != nil {
			drop(ref, "the piece cloth row does not validate ("+err.Error()+")")
			continue
		}
		p := in.Pieces[0]
		key := strings.ToUpper(strings.TrimSpace(p.PieceLineKey))
		if seen[key] {
			drop(ref, "card.json carries this piece_line_key twice")
			continue
		}
		seen[key] = true
		if !pieces[key] {
			drop(ref, "the row names a piece the imported card does not have")
			continue
		}
		if p.Empty() {
			drop(ref, "an empty row stores nothing")
			continue
		}
		plan = append(plan, p)
		imported++
	}
	if len(rows) > 0 {
		r.out.Counters.AddImported(techcardarchive.EntityPieceCloth, imported)
		r.out.Counters.AddSkipped(techcardarchive.EntityPieceCloth, skipped)
	}
	r.out.PieceClothPlan = plan
}
