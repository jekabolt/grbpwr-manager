package entity

import (
	"encoding/binary"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
)

func cfSources() ClothFormSources {
	return ClothFormSources{
		Pieces: []ClothFormPieceSource{
			{LineKey: "01FRONT", PiecesPerGarment: 2, CutSymmetry: "mirrored", Grainline: "lengthwise",
				Fusing: []string{"1", "strip", `[{"edge":"top"}]`, "", "20.0", "", "", "", "", "", "BOMFUSE"}},
			{LineKey: "01BACK", PiecesPerGarment: 1, CutSymmetry: "fold", Grainline: "lengthwise",
				Fusing: []string{"0", "", "", "", "", "", "", "", "", "", ""}},
		},
		Strips: []ClothFormStripSource{
			{LineKey: "01BIND", Qty: 1, SeamKey: "S1", Length: []string{"580", "570.00", "30.00"}, FabricLine: "BOM1"},
		},
		Seams: []ClothFormSeamSource{
			{SeamKey: "S1", Kind: TechCardSeamKindEdge, Direction: "reversed",
				SideA: []byte(`[{"piece_line_key":"01FRONT","samples":[[0,0],[1,0]]}]`),
				SideB: []byte(`[{"piece_line_key":"01BACK","samples":[[0,0],[1,0]]}]`)},
			{SeamKey: "P1", Kind: TechCardSeamKindPose, Direction: "unknown",
				SideA: []byte(`[{"piece_line_key":"01FRONT","placement":{"x":1}}]`), SideB: []byte(`[]`)},
		},
		Sheets:      map[string][]PatternSheetRef{"MAIN": {{LineKey: "SH1", URL: "u1", Version: 1}}},
		SheetSHA256: map[string]string{"SH1": strings.Repeat("1", 64), "SHFUSE": strings.Repeat("2", 64)},
		Blocks:      map[string][]PieceAreaBlockRef{"MAIN": {{BlockName: "front", PieceLineKey: "01FRONT"}, {BlockName: "back", PieceLineKey: "01BACK"}}},
		Folds:       []ClothFormFoldSource{{FoldKey: "F1/0", Body: []string{"01BACK", "1", "fold", `[0,0,0,1]`}}},
		Fabric:      []ClothFormFabricSource{{LineKey: "BOM1", Purpose: "main", Section: "fabric", MaterialId: 7, Physics: []string{"320.00", "any", "320.00", "lengthwise", ""}}},
		Mannequin: ClothFormMannequinSource{ModelId: 3, Gender: "female",
			Measurements: map[string]int{"chest": 880, "waist": 700}, PoseSchema: 2, PoseSHA256: strings.Repeat("a", 64)},
	}
}

func TestClothFormDigestIgnoresOrderAndCase(t *testing.T) {
	a := cfSources()
	b := cfSources()
	b.Pieces[0], b.Pieces[1] = b.Pieces[1], b.Pieces[0]
	b.Pieces[0].LineKey = " 01back "
	b.Strips[0].SeamKey = " s1 "
	b.Strips[0].FabricLine = "bom1"
	b.Seams[0], b.Seams[1] = b.Seams[1], b.Seams[0]
	b.Blocks["MAIN"][0], b.Blocks["MAIN"][1] = b.Blocks["MAIN"][1], b.Blocks["MAIN"][0]
	b.Fabric = append([]ClothFormFabricSource{{LineKey: "BOM2", Section: "fabric", MaterialId: 9}}, b.Fabric...)
	a.Fabric = append(a.Fabric, ClothFormFabricSource{LineKey: "bom2", Section: "fabric", MaterialId: 9})
	if da, db := a.Digest(), b.Digest(); da != db {
		t.Fatalf("digest depends on order or case:\n%+v\n%+v", da, db)
	}
}

func TestClothFormDigestEachEditMovesItsPart(t *testing.T) {
	base := cfSources().Digest()
	for _, part := range base.parts() {
		if !isLowerHex(part, clothFormPartHexLen) {
			t.Fatalf("part %q is not 32 lower hex", part)
		}
	}
	cases := []struct {
		name string
		edit func(s *ClothFormSources)
		want []ClothFormPart
	}{
		{"sheet re-uploaded", func(s *ClothFormSources) { s.Sheets["MAIN"][0].Version = 2 }, []ClothFormPart{ClothFormPartPattern}},
		{"block relinked", func(s *ClothFormSources) { s.Blocks["MAIN"][0].BlockName = "front2" }, []ClothFormPart{ClothFormPartPattern}},
		{"seam edge redrawn on the same pieces", func(s *ClothFormSources) {
			s.Seams[0].SideA = []byte(`[{"piece_line_key":"01FRONT","samples":[[0,0],[2,0]]}]`)
		}, []ClothFormPart{ClothFormPartSeams}},
		{"pose moved", func(s *ClothFormSources) {
			s.Seams[1].SideA = []byte(`[{"piece_line_key":"01FRONT","placement":{"x":2}}]`)
		}, []ClothFormPart{ClothFormPartSeams}},
		{"seam moved to another piece", func(s *ClothFormSources) {
			s.Seams[0].SideB = []byte(`[{"piece_line_key":"01BIND","samples":[[0,0],[1,0]]}]`)
		}, []ClothFormPart{ClothFormPartStructure, ClothFormPartSeams}},
		{"seam direction flipped", func(s *ClothFormSources) { s.Seams[0].Direction = "same" }, []ClothFormPart{ClothFormPartStructure}},
		{"piece added", func(s *ClothFormSources) {
			s.Pieces = append(s.Pieces, ClothFormPieceSource{LineKey: "01CUFF", PiecesPerGarment: 2})
		}, []ClothFormPart{ClothFormPartStructure, ClothFormPartPattern, ClothFormPartFabric}},
		{"cut count changed", func(s *ClothFormSources) { s.Pieces[0].PiecesPerGarment = 4 }, []ClothFormPart{ClothFormPartStructure}},
		{"piece mirrored", func(s *ClothFormSources) { s.Pieces[1].Mirrored = true }, []ClothFormPart{ClothFormPartStructure}},
		// Finding 1: the columns that change the shape but were not in the digest.
		{"piece made ungraded", func(s *ClothFormSources) { s.Pieces[0].Ungraded = true }, []ClothFormPart{ClothFormPartPattern}},
		{"grainline turned", func(s *ClothFormSources) { s.Pieces[0].Grainline = "bias" }, []ClothFormPart{ClothFormPartFabric}},
		{"fusing width changed", func(s *ClothFormSources) { s.Pieces[0].Fusing[4] = "25.0" }, []ClothFormPart{ClothFormPartFabric}},
		{"piece fused", func(s *ClothFormSources) { s.Pieces[1].Fusing[0] = "1" }, []ClothFormPart{ClothFormPartFabric}},
		{"strip widened", func(s *ClothFormSources) { s.Strips[0].Length[2] = "35.00" }, []ClothFormPart{ClothFormPartPattern}},
		{"strip cut longer (a longer seam, a typed cut)", func(s *ClothFormSources) { s.Strips[0].Length[0] = "640" }, []ClothFormPart{ClothFormPartPattern}},
		{"strip overlap changed the sewn length", func(s *ClothFormSources) { s.Strips[0].Length[1] = "560.00" }, []ClothFormPart{ClothFormPartPattern}},
		{"strip length became unknown (stale seam)", func(s *ClothFormSources) { s.Strips[0].Length[0], s.Strips[0].Length[1] = "", "" }, []ClothFormPart{ClothFormPartPattern}},
		{"strip count changed", func(s *ClothFormSources) { s.Strips[0].Qty = 2 }, []ClothFormPart{ClothFormPartStructure}},
		{"strip moved to another seam", func(s *ClothFormSources) { s.Strips[0].SeamKey = "S2" }, []ClothFormPart{ClothFormPartStructure}},
		{"strip cut from another line", func(s *ClothFormSources) { s.Strips[0].FabricLine = "BOM2" }, []ClothFormPart{ClothFormPartFabric}},
		// Finding 2: the same url and version, other bytes.
		{"sheet bytes replaced in place", func(s *ClothFormSources) { s.SheetSHA256["SH1"] = strings.Repeat("3", 64) }, []ClothFormPart{ClothFormPartPattern}},
		{"fold edited", func(s *ClothFormSources) { s.Folds[0].Body[3] = `[0,0,0,2]` }, []ClothFormPart{ClothFormPartFolds}},
		{"fabric swapped", func(s *ClothFormSources) { s.Fabric[0].MaterialId = 8 }, []ClothFormPart{ClothFormPartFabric}},
		{"line weight typed on the card", func(s *ClothFormSources) { s.Fabric[0].Physics[0] = "300.00" }, []ClothFormPart{ClothFormPartFabric}},
		{"catalogue fabric heavier", func(s *ClothFormSources) { s.Fabric[0].Physics[2] = "340.00" }, []ClothFormPart{ClothFormPartFabric}},
		{"catalogue fabric shrinks", func(s *ClothFormSources) { s.Fabric[0].Physics[4] = "3.00" }, []ClothFormPart{ClothFormPartFabric}},
		{"measurement changed", func(s *ClothFormSources) { s.Mannequin.Measurements["chest"] = 900 }, []ClothFormPart{ClothFormPartMannequin}},
		// A sheet outside the cloth scopes (an interlining sheet) is not read.
		{"sheet outside the cloth scopes replaced", func(s *ClothFormSources) { s.SheetSHA256["SHFUSE"] = strings.Repeat("4", 64) }, nil},
		{"pose of the model changed", func(s *ClothFormSources) { s.Mannequin.PoseSHA256 = strings.Repeat("b", 64) }, []ClothFormPart{ClothFormPartMannequin}},
		// Re-review: the card read repairs a dangling interlining reference after the rows are read.
		{"the read repairs the card", func(s *ClothFormSources) { s.ReadRepair = strings.Repeat("c", 64) }, []ClothFormPart{ClothFormPartPattern}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := cfSources()
			tc.edit(&s)
			if got := base.Moved(s.Digest()); !reflect.DeepEqual(got, tc.want) && (len(got) > 0 || len(tc.want) > 0) {
				t.Fatalf("moved = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestClothFormReadRepairNamesTheRepairedAnswer(t *testing.T) {
	a, b := cfSources(), cfSources()
	a.ReadRepair, b.ReadRepair = strings.Repeat("c", 64), strings.Repeat("d", 64)
	if a.Digest() == b.Digest() {
		t.Fatal("two repaired answers must not hash alike")
	}
	if a.Digest() == cfSources().Digest() {
		t.Fatal("a repaired answer must not hash like the stored card")
	}
}

// CardInput hands out the very values the token hashes: the mannequin, the resolved strip width of a
// strip-fused piece only, the catalogue fabric of a material line only.
func TestClothFormCardInput(t *testing.T) {
	slot := ClothFormSlot{TechCardId: 12, SizeId: 3, ModelId: 3}
	s := cfSources()
	s.Fabric = append(s.Fabric, ClothFormFabricSource{LineKey: "BOM2", Section: "fabric", Physics: []string{"", "", "", "", ""}})
	in := s.CardInput(slot)
	if in.Token != s.Digest().Token(slot) {
		t.Fatal("the token is the token of these sources")
	}
	if !reflect.DeepEqual(in.Mannequin, s.Mannequin) {
		t.Fatalf("mannequin = %+v", in.Mannequin)
	}
	if !reflect.DeepEqual(in.FusingWidthMm, map[string]string{"01FRONT": "20.0"}) {
		t.Fatalf("fusing widths = %v", in.FusingWidthMm)
	}
	if len(in.Fabric) != 1 || in.Fabric[0].LineKey != "BOM1" {
		t.Fatalf("fabric = %+v", in.Fabric)
	}
	if w, d, sh := in.Fabric[0].Catalogue(); w != "320.00" || d != "lengthwise" || sh != "" {
		t.Fatalf("catalogue = %q %q %q", w, d, sh)
	}
}

func TestClothFormDefaultMannequinIgnoresModelFields(t *testing.T) {
	a, b := cfSources(), cfSources()
	a.Mannequin = ClothFormMannequinSource{}
	b.Mannequin = ClothFormMannequinSource{Gender: "male"}
	if a.Digest().Mannequin != b.Digest().Mannequin {
		t.Fatal("model 0 is the default mannequin whatever else is set")
	}
	if a.Digest().Mannequin == cfSources().Digest().Mannequin {
		t.Fatal("a fit model must not hash as the default mannequin")
	}
}

func TestClothFormTokenRoundTrip(t *testing.T) {
	slot := ClothFormSlot{TechCardId: 12, SizeId: 3, ModelId: 0}
	d := cfSources().Digest()
	gotSlot, gotD, err := ParseClothFormToken(d.Token(slot))
	if err != nil || gotSlot != slot || gotD != d {
		t.Fatalf("round trip: %v %+v %+v", err, gotSlot, gotD)
	}
	good := d.Token(slot)
	if !strings.HasPrefix(good, "cf2.") {
		t.Fatalf("the save token is cf2: %q", good)
	}
	// The state id is a hash of the token, not the token under another prefix: equal states give
	// equal ids, the token cannot be rebuilt from it, and a save refuses it — the save token comes
	// only from GetTechCard, with the data it describes.
	state := d.StateId(slot)
	if !strings.HasPrefix(state, "cf1.") || len(state) != len("cf1.")+32 || !isLowerHex(state[4:], 32) {
		t.Fatalf("the state id is cf1.<32 hex>: %q", state)
	}
	if state != cfSources().Digest().StateId(slot) {
		t.Fatal("equal states must give equal state ids")
	}
	for _, p := range d.parts() {
		if strings.Contains(state, p) {
			t.Fatalf("the state id must not carry a part of the token: %q", state)
		}
	}
	other := d
	other.Fabric = strings.Repeat("0", 32)
	if other.StateId(slot) == state || d.StateId(ClothFormSlot{TechCardId: 12, SizeId: 4}) == state {
		t.Fatal("another digest or slot must give another state id")
	}
	_, _, err = ParseClothFormToken(state)
	var ve *ValidationError
	if !errors.As(err, &ve) || ve.Reason != "invalid_token" || !strings.Contains(ve.HowToFix, "GetTechCard") {
		t.Fatalf("a cf1 state id must be refused with the hint: %v", err)
	}
	bad := []string{
		"",
		state,
		strings.Replace(good, "cf2.", "cf3.", 1),
		strings.TrimSuffix(good, "."+d.Mannequin),
		good + ".00",
		strings.Replace(good, ".12.", ".012.", 1),
		strings.Replace(good, ".12.", ".-12.", 1),
		strings.Replace(good, d.Pattern, strings.ToUpper(d.Pattern), 1),
		strings.Replace(good, d.Pattern, d.Pattern[:31], 1),
	}
	for _, tok := range bad {
		if _, _, err := ParseClothFormToken(tok); err == nil {
			t.Errorf("token %q parsed", tok)
		}
	}
}

func TestClothFormBuildDigest(t *testing.T) {
	a := ClothFormBuild{SolverVersion: "s1", FabricByPanel: map[string]string{"BP": "cotton", "FP": "cotton"}}
	b := ClothFormBuild{SolverVersion: " s1 ", FabricByPanel: map[string]string{" FP": "cotton ", "BP": "cotton"}}
	if err := NormalizeClothFormBuild(&a); err != nil {
		t.Fatal(err)
	}
	if err := NormalizeClothFormBuild(&b); err != nil {
		t.Fatal(err)
	}
	if a.Digest() != b.Digest() {
		t.Fatal("normalised builds must hash alike")
	}
	c := a
	c.SolverVersion = "s2"
	if a.Digest() == c.Digest() {
		t.Fatal("solver version must move the build digest")
	}
	if (ClothFormBuild{SolverVersion: "s1"}).Digest() != (ClothFormBuild{SolverVersion: "s1", FabricByPanel: map[string]string{}}).Digest() {
		t.Fatal("nil and empty fabric maps must hash alike")
	}
	if err := NormalizeClothFormBuild(&ClothFormBuild{}); err == nil {
		t.Fatal("solver_version is required")
	}
	if err := NormalizeClothFormBuild(&ClothFormBuild{SolverVersion: "s", FabricByPanel: map[string]string{" a": "x", "a ": "y"}}); err == nil {
		t.Fatal("panel ids equal after trim must be refused")
	}
}

func TestJudgeClothForm(t *testing.T) {
	cur := cfSources().Digest()
	if st, moved, ok := JudgeClothForm(cur, "b", ClothFormFormatV1, cur, "b"); !ok || st != ClothFormStateFresh || moved != nil {
		t.Fatalf("same input: %v %v %v", st, moved, ok)
	}
	old := cur
	old.Pattern = strings.Repeat("0", 32)
	st, moved, ok := JudgeClothForm(old, "a", ClothFormFormatV1, cur, "b")
	if !ok || st != ClothFormStateStale || !reflect.DeepEqual(moved, []ClothFormPart{ClothFormPartPattern, ClothFormPartBuild}) {
		t.Fatalf("pattern + build moved: %v %v %v", st, moved, ok)
	}
	old.Structure = strings.Repeat("0", 32)
	if _, _, ok := JudgeClothForm(old, "b", ClothFormFormatV1, cur, "b"); ok {
		t.Fatal("a moved structure is unusable")
	}
	if _, _, ok := JudgeClothForm(cur, "b", 2, cur, "b"); ok {
		t.Fatal("another format is unusable")
	}
}

func TestClothFormInputDigest(t *testing.T) {
	d := cfSources().Digest()
	a := ClothFormInputDigest(d, "b1", 1)
	if len(a) != 64 || a == ClothFormInputDigest(d, "b2", 1) || a == ClothFormInputDigest(d, "b1", 2) {
		t.Fatal("input digest must cover the build and the format")
	}
}

// cfPayload builds a valid square of two triangles split into two panels.
func cfPayload() ClothFormPayload {
	f32 := func(vals ...float32) []byte {
		b := make([]byte, 4*len(vals))
		for i, v := range vals {
			binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(v))
		}
		return b
	}
	u32 := func(vals ...uint32) []byte {
		b := make([]byte, 4*len(vals))
		for i, v := range vals {
			binary.LittleEndian.PutUint32(b[4*i:], v)
		}
		return b
	}
	return ClothFormPayload{
		FormatVersion: ClothFormFormatV1, VertexCount: 4, TriangleCount: 2,
		Positions: f32(0, 1, 0, 0.5, 1, 0, 0.5, 1.5, 0, 0, 1.5, 0.1),
		Flat:      f32(0, 0, 0.5, 0, 0.5, 0.5, 0, 0.5),
		Triangles: u32(0, 1, 2, 0, 2, 3),
		Panels:    []ClothFormPanel{{Id: "FP", VertexStart: 0, VertexCount: 3}, {Id: "BP", VertexStart: 3, VertexCount: 1}},
		Settle:    ClothFormSettle{Reason: ClothFormSettleRest, ThresholdMm: 0.5, WindowSteps: 12, Steps: 340, ResidualMm: 0.31},
	}
}

func TestValidateClothFormPayload(t *testing.T) {
	ok := cfPayload()
	if err := ValidateClothFormPayload(&ok); err != nil {
		t.Fatalf("valid payload refused: %v", err)
	}
	nan := math.Float32bits(float32(math.NaN()))
	cases := []struct {
		name   string
		edit   func(p *ClothFormPayload)
		reason string
	}{
		{"format", func(p *ClothFormPayload) { p.FormatVersion = 2 }, "unsupported"},
		{"no vertices", func(p *ClothFormPayload) { p.VertexCount = 0 }, "out_of_range"},
		{"too many vertices", func(p *ClothFormPayload) { p.VertexCount = ClothFormMaxVertices + 1 }, "out_of_range"},
		{"short positions", func(p *ClothFormPayload) { p.Positions = p.Positions[:44] }, "wrong_length"},
		{"short flat", func(p *ClothFormPayload) { p.Flat = p.Flat[:28] }, "wrong_length"},
		{"short triangles", func(p *ClothFormPayload) { p.Triangles = p.Triangles[:20] }, "wrong_length"},
		{"nan", func(p *ClothFormPayload) { binary.LittleEndian.PutUint32(p.Positions[8:], nan) }, "not_finite_or_out_of_range"},
		{"exploded", func(p *ClothFormPayload) { binary.LittleEndian.PutUint32(p.Flat[4:], math.Float32bits(1e5)) }, "not_finite_or_out_of_range"},
		{"index past the end", func(p *ClothFormPayload) { binary.LittleEndian.PutUint32(p.Triangles[20:], 4) }, "index_out_of_range"},
		{"degenerate", func(p *ClothFormPayload) { binary.LittleEndian.PutUint32(p.Triangles[4:], 0) }, "degenerate"},
		{"no panels", func(p *ClothFormPayload) { p.Panels = nil }, "out_of_range"},
		{"gap", func(p *ClothFormPayload) { p.Panels[1].VertexStart = 4 }, "not_contiguous"},
		{"short cover", func(p *ClothFormPayload) { p.Panels = p.Panels[:1] }, "not_contiguous"},
		{"overrun", func(p *ClothFormPayload) { p.Panels[1].VertexCount = 2 }, "not_contiguous"},
		{"duplicate id", func(p *ClothFormPayload) { p.Panels[1].Id = " FP " }, "duplicate"},
		{"empty id", func(p *ClothFormPayload) { p.Panels[0].Id = " " }, "required"},
		{"no settle", func(p *ClothFormPayload) { p.Settle = ClothFormSettle{} }, "unsupported"},
		{"settle reason", func(p *ClothFormPayload) { p.Settle.Reason = "converged" }, "unsupported"},
		{"rest without threshold", func(p *ClothFormPayload) { p.Settle.ThresholdMm = 0 }, "out_of_range"},
		{"rest with a nan threshold", func(p *ClothFormPayload) { p.Settle.ThresholdMm = math.NaN() }, "out_of_range"},
		// Finding 3: a near-zero threshold with a huge move must not pass for rest.
		{"rest on a 1e-300 threshold", func(p *ClothFormPayload) { p.Settle.ThresholdMm, p.Settle.ResidualMm = 1e-300, 100000 }, "out_of_range"},
		{"rest on a threshold over 5 mm", func(p *ClothFormPayload) { p.Settle.ThresholdMm, p.Settle.ResidualMm = 6, 0.1 }, "out_of_range"},
		{"step limit on a threshold over 5 mm", func(p *ClothFormPayload) {
			p.Settle.Reason, p.Settle.ThresholdMm = ClothFormSettleStepLimit, 6
		}, "out_of_range"},
		{"rest with the move at the threshold", func(p *ClothFormPayload) { p.Settle.ResidualMm = 0.5 }, "not_at_rest"},
		{"rest with the move over the threshold", func(p *ClothFormPayload) { p.Settle.ResidualMm = 100000 }, "not_at_rest"},
		{"rest without window", func(p *ClothFormPayload) { p.Settle.WindowSteps = 0 }, "out_of_range"},
		{"no steps", func(p *ClothFormPayload) { p.Settle.Steps = 0 }, "out_of_range"},
		{"negative residual", func(p *ClothFormPayload) { p.Settle.ResidualMm = -0.1 }, "out_of_range"},
		{"infinite residual", func(p *ClothFormPayload) { p.Settle.ResidualMm = math.Inf(1) }, "out_of_range"},
		{"fixed with a threshold", func(p *ClothFormPayload) { p.Settle.Reason = ClothFormSettleFixed }, "not_used_by_fixed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := cfPayload()
			tc.edit(&p)
			err := ValidateClothFormPayload(&p)
			var ve *ValidationError
			if !errors.As(err, &ve) || ve.Reason != tc.reason {
				t.Fatalf("err = %v, want reason %q", err, tc.reason)
			}
		})
	}
}

func TestValidateClothFormSaveChecksTheTokenSlot(t *testing.T) {
	slot := ClothFormSlot{TechCardId: 5, SizeId: 2}
	d := cfSources().Digest()
	in := ClothFormSave{Slot: slot, Build: ClothFormBuild{SolverVersion: "s1"}, ComputedOnToken: d.Token(slot), Form: cfPayload()}
	got, err := ValidateClothFormSave(&in)
	if err != nil || got != d {
		t.Fatalf("valid save refused: %v", err)
	}
	in.ComputedOnToken = d.Token(ClothFormSlot{TechCardId: 5, SizeId: 2, ModelId: 1})
	_, err = ValidateClothFormSave(&in)
	var ve *ValidationError
	if !errors.As(err, &ve) || ve.Reason != "token_slot_mismatch" || ve.Field != "computed_on_token" {
		t.Fatalf("err = %v, want token_slot_mismatch", err)
	}
	// A state id is not a save token, under its own prefix or under the token's.
	for _, state := range []string{d.StateId(slot), "cf2." + strings.TrimPrefix(d.StateId(slot), "cf1.")} {
		in.ComputedOnToken = state
		_, err = ValidateClothFormSave(&in)
		if !errors.As(err, &ve) || ve.Reason != "invalid_token" || ve.Field != "computed_on_token" {
			t.Fatalf("state id %q: err = %v, want invalid_token", state, err)
		}
	}
}

func TestValidateClothFormSettleAcceptsEachReason(t *testing.T) {
	for _, st := range []ClothFormSettle{
		{Reason: ClothFormSettleRest, ThresholdMm: 0.5, WindowSteps: 12, Steps: 340, ResidualMm: 0.31},
		{Reason: ClothFormSettleStepLimit, ThresholdMm: 0.5, WindowSteps: 12, Steps: 480, ResidualMm: 2.4},
		{Reason: ClothFormSettleFixed, Steps: 120, ResidualMm: 2.27},
		{Reason: ClothFormSettleRest, ThresholdMm: ClothFormSettleMinThresholdMm, WindowSteps: 12, Steps: 900, ResidualMm: 0.005},
		{Reason: ClothFormSettleRest, ThresholdMm: ClothFormSettleMaxThresholdMm, WindowSteps: 12, Steps: 60, ResidualMm: 4.9},
		// The step limit records where it stopped: a last move below the threshold is not a rest.
		{Reason: ClothFormSettleStepLimit, ThresholdMm: 0.5, WindowSteps: 12, Steps: 480, ResidualMm: 0.1},
	} {
		if err := ValidateClothFormSettle(st); err != nil {
			t.Errorf("%+v refused: %v", st, err)
		}
	}
}

// A rest is kept only against a non-rest; otherwise the newer bytes win — no eternal winner.
func TestClothFormSettleReplaces(t *testing.T) {
	rest := func(th, res float64) ClothFormSettle {
		return ClothFormSettle{Reason: ClothFormSettleRest, ThresholdMm: th, WindowSteps: 12, Steps: 300, ResidualMm: res}
	}
	limit := func(res float64) ClothFormSettle {
		return ClothFormSettle{Reason: ClothFormSettleStepLimit, ThresholdMm: 0.5, WindowSteps: 12, Steps: 480, ResidualMm: res}
	}
	fixed := func(res float64) ClothFormSettle {
		return ClothFormSettle{Reason: ClothFormSettleFixed, Steps: 120, ResidualMm: res}
	}
	cases := []struct {
		name         string
		next, stored ClothFormSettle
		want         bool
	}{
		{"rest beats a fixed run", rest(0.5, 0.4), fixed(0.1), true},
		{"a fixed run never beats rest", fixed(0.01), rest(0.5, 0.4), false},
		{"rest beats the step limit", rest(0.5, 0.49), limit(0.2), true},
		{"the step limit never beats rest", limit(0.01), rest(0.5, 0.49), false},
		{"a newer rest wins on a looser threshold", rest(0.5, 0.1), rest(0.01, 0.001), true},
		{"a newer rest wins with a larger move", rest(0.5, 0.3), rest(0.5, 0.2), true},
		{"a newer rest wins on a stricter threshold", rest(0.25, 0.24), rest(0.5, 0.1), true},
		{"two non-rests: the newer wins", limit(2.4), fixed(1.2), true},
		{"two non-rests: the newer wins either way", fixed(1.2), limit(0.1), true},
	}
	for _, tc := range cases {
		if got := ClothFormSettleReplaces(tc.next, tc.stored); got != tc.want {
			t.Errorf("%s: ClothFormSettleReplaces = %v, want %v", tc.name, got, tc.want)
		}
	}
	// No record stays forever: whatever a stored rest claims, the next valid rest replaces it.
	extreme := rest(ClothFormSettleMinThresholdMm, 0)
	if !ClothFormSettleReplaces(rest(ClothFormSettleMaxThresholdMm, 4.9), extreme) {
		t.Fatal("a rest on the strictest threshold must not win forever")
	}
}
