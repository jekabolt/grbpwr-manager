package techcard

import (
	"database/sql"
	"reflect"
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/fusingops"
)

// THE CLOTH FORM HASHES THE ANSWER, NOT THE ROWS BEHIND IT (finding 5 of the third review).
//
// A piece whose interlining points at a lining line is a dangling reference: every card read drops
// the piece's fusing and the sheets and DXF block links of that line, while the rows keep them until
// a save writes the repaired card. The token taken on the repaired read and the token after that
// save must be one token, or the save of a card that changed nothing for the client makes its shape
// stale. The pieces, the sheets and the block links are therefore hashed from the repaired answer.
func TestClothFormHashesTheRepairedAnswer(t *testing.T) {
	const (
		front, back       = "PFRONT", "PBACK"
		shell, lining     = "LSHELL", "LLINING"
		interlining       = "LFUSE"
		sheetMain, sheetL = "SMAIN", "SLINING"
	)
	ns := func(v string) sql.NullString { return sql.NullString{String: v, Valid: true} }
	lines := []entity.RollGoodsLine{
		{LineKey: shell, Purpose: string(entity.BomPurposeMain), Section: entity.BomSectionFabric},
		{LineKey: lining, Purpose: string(entity.BomPurposeLining), Section: entity.BomSectionLining},
		{LineKey: interlining, Section: entity.BomSectionInterlining},
	}
	stored := func() *entity.TechCard {
		var c entity.TechCard
		c.BomItems = []entity.TechCardBomItem{
			{LineKey: shell, Section: entity.BomSectionFabric, Purpose: ns(string(entity.BomPurposeMain))},
			{LineKey: lining, Section: entity.BomSectionLining, Purpose: ns(string(entity.BomPurposeLining))},
			{LineKey: interlining, Section: entity.BomSectionInterlining},
		}
		c.Pieces = []entity.TechCardPiece{
			{LineKey: front, Fused: true, FusingMode: ns(string(entity.PieceFusingModeStrip)), FusingBomLineKey: lining},
			{LineKey: back, Fused: true, FusingMode: ns(string(entity.PieceFusingModeFull)), FusingBomLineKey: interlining},
		}
		c.Patterns = []entity.TechCardSizePattern{
			{LineKey: sheetMain, URL: "u/main.dxf", Version: 3, FabricPurpose: ns(string(entity.BomPurposeMain)), SHA256: ns("aa")},
			{LineKey: sheetL, URL: "u/lining.dxf", Version: 1, BomLineKey: ns(lining), SHA256: ns("bb")},
		}
		c.PieceDxfAliases = []entity.TechCardPieceDxfAlias{
			{FabricPurpose: string(entity.BomPurposeMain), BlockName: "FRONT", PieceLineKey: front},
			{BomLineKey: lining, BlockName: "FRONT-L", PieceLineKey: front},
		}
		return &c
	}
	// What the digest query reads off the rows: a fused row with its resolved fusing, an unfused row
	// with "0" and every fusing column "".
	fusedRow := func(key, mode, line string) entity.ClothFormPieceSource {
		return entity.ClothFormPieceSource{LineKey: key, Grainline: "lengthwise",
			Fusing: []string{"1", mode, "", "", "12", "3", "0", "cut", "lengthwise", "", line}}
	}
	unfusedRow := func(key string) entity.ClothFormPieceSource {
		return entity.ClothFormPieceSource{LineKey: key, Grainline: "lengthwise",
			Fusing: []string{"0", "", "", "", "", "", "", "", "", "", ""}}
	}
	type hashed struct {
		pieces []entity.ClothFormPieceSource
		sheets map[string][]entity.PatternSheetRef
		blocks map[string][]entity.PieceAreaBlockRef
		shas   map[string]string
	}
	hash := func(card *entity.TechCard, rows []entity.ClothFormPieceSource) hashed {
		fusingops.DropDanglingFusingRefs(&card.TechCardInsert)
		answeredPieceFusing(rows, card)
		sh, bl, shas := answeredSheets(card)
		return hashed{rows, sheetRefsByScope(sh, lines), blockRefsByScope(bl, lines), shas}
	}

	// Repaired on read: the rows still fuse the front piece on the lining line and hold its sheet and
	// block link.
	onRead := hash(stored(), []entity.ClothFormPieceSource{
		fusedRow(front, "strip", lining), fusedRow(back, "full", interlining),
	})
	// The same card once a save has written the repair: the front row is unfused, the lining sheet
	// and block link are gone.
	saved := stored()
	saved.Pieces[0] = entity.TechCardPiece{LineKey: front}
	saved.Patterns = saved.Patterns[:1]
	saved.PieceDxfAliases = saved.PieceDxfAliases[:1]
	afterSave := hash(saved, []entity.ClothFormPieceSource{unfusedRow(front), fusedRow(back, "full", interlining)})

	if !reflect.DeepEqual(onRead, afterSave) {
		t.Fatalf("repaired on read and saved repaired hash apart:\n read %+v\n save %+v", onRead, afterSave)
	}

	// The fixture really carries what the repair drops, so the equality above is not vacuous.
	raw := stored()
	sh, bl, _ := answeredSheets(raw)
	if reflect.DeepEqual(sheetRefsByScope(sh, lines), onRead.sheets) || reflect.DeepEqual(blockRefsByScope(bl, lines), onRead.blocks) {
		t.Fatal("the stored card's sheets and block links must differ from the repaired answer's")
	}
	if got := onRead.pieces[1].Fusing; got[0] != "1" || got[10] != interlining {
		t.Fatalf("a piece the answer still fuses keeps the fusing read off its row, got %v", got)
	}
	if _, ok := onRead.shas[sheetL]; ok {
		t.Fatal("the bytes of a sheet the answer dropped are not hashed")
	}
}

// A piece the answer does not know (no such line on the card) keeps its row: the overlay only
// un-fuses what the answer un-fused.
func TestAnsweredPieceFusingLeavesUnknownPieces(t *testing.T) {
	rows := []entity.ClothFormPieceSource{{LineKey: "P1", Fusing: []string{"1", "full", "", "", "", "3", "0", "cut", "lengthwise", "", "L"}}}
	want := append([]string(nil), rows[0].Fusing...)
	answeredPieceFusing(rows, &entity.TechCard{})
	if !reflect.DeepEqual(rows[0].Fusing, want) {
		t.Fatalf("fusing = %v, want %v", rows[0].Fusing, want)
	}
}
