package entity

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// CLOTH FORM (tech_card_cloth_form, 0497) — the fitted shape of a garment, computed in the browser.
//
// The browser cloth solver drapes the card's pieces on a mannequin. The first drape takes minutes;
// a re-fit that starts from an earlier shape takes seconds. The server keeps those shapes and owns
// the one judgement that could be forged in the dangerous direction — «this shape was computed on
// the card as it is NOW». THE CLIENT NEVER SUPPLIES THAT: the store computes the input digest from
// its own tables (ClothFormSources), part by part, and recomputes it on every read.
//
// Only the BUILD part comes from the client: what the server does not hold (solver version, mesh
// parameters, scene builder, mannequin body asset, fabric per panel). It is a description of how the
// shape was made, not a copy of server data, so it cannot drift the way a copied fingerprint does.
//
// States: fresh — every part equal; stale — the structure and the format are the same, something
// else moved (the shape is kept: the solver re-fits from it); none — no row, or no row with today's
// structure and format.

const (
	// ClothFormFormatV1 is the payload layout: positions f32 LE xyz × V (metres, scene frame, scene
	// vertex order), flat f32 LE uv × V, triangles u32 LE × 3 × T, panels contiguous over [0, V).
	ClothFormFormatV1 = 1
	// ClothFormMaxVertices / ClothFormMaxTriangles bound one row: 100k vertices ≈ 3.6 MB with the
	// mesh, which fits the 50 MiB gRPC limit and a base64 JSON body with room to spare.
	ClothFormMaxVertices  = 100_000
	ClothFormMaxTriangles = 400_000
	ClothFormMaxPanels    = 256
	// ClothFormMaxAbsCoord rejects garbage (an exploded solve) before it is stored: no garment
	// coordinate, 3D or flat, is 100 metres from the origin.
	ClothFormMaxAbsCoord = 100.0
	// ClothFormKeepVersions is how many shapes one slot keeps; the one matching today's input is
	// never pruned. OWNER QUESTION (default 3): see the report.
	ClothFormKeepVersions = 3

	clothFormBuildFieldMaxLen = 128
	clothFormPanelIdMaxLen    = 64
	clothFormMaxFabricEntries = 256
	clothFormDigestAlgo       = "cloth-form-input/v1"
	clothFormTokenPrefix      = "cf1"
	clothFormPartHexLen       = 32
)

// ErrClothFormStructureMoved: the card's pieces or seam topology changed between the token the
// client took and the save — the shape is not a shape of today's garment at all. Nothing was written.
var ErrClothFormStructureMoved = errors.New("cloth form: the card's pieces or seams changed since the form was computed")

// ClothFormState is the answer of a read.
type ClothFormState string

const (
	ClothFormStateNone  ClothFormState = "none"
	ClothFormStateFresh ClothFormState = "fresh"
	ClothFormStateStale ClothFormState = "stale"
)

// ClothFormPart names one part of the input digest; a stale answer lists the parts that moved.
type ClothFormPart string

const (
	ClothFormPartStructure ClothFormPart = "structure"
	ClothFormPartPattern   ClothFormPart = "pattern"
	ClothFormPartSeams     ClothFormPart = "seams"
	ClothFormPartFolds     ClothFormPart = "folds"
	ClothFormPartFabric    ClothFormPart = "fabric"
	ClothFormPartMannequin ClothFormPart = "mannequin"
	ClothFormPartBuild     ClothFormPart = "build"
)

// ClothFormSlot addresses the shapes of one garment on one mannequin: card × size × fit model.
// ModelId 0 is the default mannequin (stored as model_id NULL).
type ClothFormSlot struct {
	TechCardId int
	SizeId     int
	ModelId    int
}

// ValidateClothFormSlot checks the ids are well formed (existence is the store's check).
func ValidateClothFormSlot(s ClothFormSlot) error {
	if s.TechCardId <= 0 {
		return NewFieldViolation("tech_card_id", "required", "", "")
	}
	if s.SizeId <= 0 {
		return NewFieldViolation("size_id", "required", "", "")
	}
	if s.ModelId < 0 {
		return NewFieldViolation("model_id", "invalid", "", "0 is the default mannequin")
	}
	return nil
}

// ClothFormBuild is the client's description of how a shape was made — the inputs the server does
// not hold. Two equal builds on equal server inputs produce interchangeable shapes.
type ClothFormBuild struct {
	SolverVersion string            `json:"solver_version"`
	Mesher        string            `json:"mesher"`
	SceneBuilder  string            `json:"scene_builder"`
	Body          string            `json:"body"`
	FabricByPanel map[string]string `json:"fabric_by_panel"`
}

// NormalizeClothFormBuild trims every field in place and validates lengths; solver_version is required.
func NormalizeClothFormBuild(b *ClothFormBuild) error {
	fields := []struct {
		name string
		v    *string
	}{
		{"build.solver_version", &b.SolverVersion},
		{"build.mesher", &b.Mesher},
		{"build.scene_builder", &b.SceneBuilder},
		{"build.body", &b.Body},
	}
	for _, f := range fields {
		*f.v = strings.TrimSpace(*f.v)
		if err := checkClothFormText(f.name, *f.v, clothFormBuildFieldMaxLen); err != nil {
			return err
		}
	}
	if b.SolverVersion == "" {
		return NewFieldViolation("build.solver_version", "required", "", "")
	}
	if len(b.FabricByPanel) > clothFormMaxFabricEntries {
		return NewFieldViolation("build.fabric_by_panel", "too_many", "", fmt.Sprintf("at most %d panels", clothFormMaxFabricEntries))
	}
	norm := make(map[string]string, len(b.FabricByPanel))
	for k, v := range b.FabricByPanel {
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if k == "" {
			return NewFieldViolation("build.fabric_by_panel", "empty_panel_id", "", "")
		}
		if err := checkClothFormText("build.fabric_by_panel", k, clothFormPanelIdMaxLen); err != nil {
			return err
		}
		if err := checkClothFormText("build.fabric_by_panel["+k+"]", v, clothFormBuildFieldMaxLen); err != nil {
			return err
		}
		if _, dup := norm[k]; dup {
			return NewFieldViolation("build.fabric_by_panel", "duplicate_panel_id", k, "")
		}
		norm[k] = v
	}
	b.FabricByPanel = norm
	return nil
}

func checkClothFormText(field, v string, max int) error {
	if !utf8.ValidString(v) {
		return NewFieldViolation(field, "invalid_utf8", "", "")
	}
	if utf8.RuneCountInString(v) > max {
		return NewFieldViolation(field, "too_long", "", fmt.Sprintf("at most %d characters", max))
	}
	return nil
}

// Digest is the build part of the input digest. json.Marshal sorts map keys, so it is canonical.
func (b ClothFormBuild) Digest() string {
	fabric := b.FabricByPanel
	if fabric == nil {
		fabric = map[string]string{}
	}
	return clothFormPartDigest(ClothFormPartBuild, []any{b.SolverVersion, b.Mesher, b.SceneBuilder, b.Body, fabric})
}

// ClothFormDigest is the server-computed part of the input digest, one 32-hex value per part.
type ClothFormDigest struct {
	Structure string
	Pattern   string
	Seams     string
	Folds     string
	Fabric    string
	Mannequin string
}

func (d ClothFormDigest) parts() []string {
	return []string{d.Structure, d.Pattern, d.Seams, d.Folds, d.Fabric, d.Mannequin}
}

// Moved lists the parts that differ between d and other, in a fixed order.
func (d ClothFormDigest) Moved(other ClothFormDigest) []ClothFormPart {
	names := []ClothFormPart{ClothFormPartStructure, ClothFormPartPattern, ClothFormPartSeams,
		ClothFormPartFolds, ClothFormPartFabric, ClothFormPartMannequin}
	a, b := d.parts(), other.parts()
	var out []ClothFormPart
	for i := range names {
		if a[i] != b[i] {
			out = append(out, names[i])
		}
	}
	return out
}

// Token is the opaque value the client takes BEFORE reading the card data a shape is computed on and
// hands back with the save: cf1.<card>.<size>.<model>.<six parts>.
func (d ClothFormDigest) Token(slot ClothFormSlot) string {
	return strings.Join(append([]string{clothFormTokenPrefix,
		strconv.Itoa(slot.TechCardId), strconv.Itoa(slot.SizeId), strconv.Itoa(slot.ModelId)},
		d.parts()...), ".")
}

// ParseClothFormToken is the strict inverse of Token.
func ParseClothFormToken(tok string) (ClothFormSlot, ClothFormDigest, error) {
	bad := func(why string) (ClothFormSlot, ClothFormDigest, error) {
		return ClothFormSlot{}, ClothFormDigest{}, NewFieldViolation("computed_on_token", "invalid_token", "", why)
	}
	f := strings.Split(strings.TrimSpace(tok), ".")
	if len(f) != 10 || f[0] != clothFormTokenPrefix {
		return bad("take current_token from GetTechCardClothForm")
	}
	ids := make([]int, 3)
	for i := range ids {
		n, err := strconv.Atoi(f[1+i])
		if err != nil || n < 0 || strconv.Itoa(n) != f[1+i] {
			return bad("malformed id")
		}
		ids[i] = n
	}
	for _, p := range f[4:] {
		if !isLowerHex(p, clothFormPartHexLen) {
			return bad("malformed digest")
		}
	}
	return ClothFormSlot{TechCardId: ids[0], SizeId: ids[1], ModelId: ids[2]},
		ClothFormDigest{Structure: f[4], Pattern: f[5], Seams: f[6], Folds: f[7], Fabric: f[8], Mannequin: f[9]}, nil
}

func isLowerHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ClothFormInputDigest is the row key inside a slot: the full input (server parts + build + format).
func ClothFormInputDigest(d ClothFormDigest, buildDigest string, formatVersion int) string {
	sum := sha256.Sum256([]byte(strings.Join(append(append([]string{clothFormDigestAlgo,
		strconv.Itoa(formatVersion)}, d.parts()...), buildDigest), "|")))
	return hex.EncodeToString(sum[:])
}

func clothFormPartDigest(part ClothFormPart, items any) string {
	blob, err := json.Marshal(struct {
		Algo  string        `json:"a"`
		Part  ClothFormPart `json:"p"`
		Items any           `json:"i"`
	}{clothFormDigestAlgo, part, items})
	if err != nil {
		// The items are strings and numbers; Marshal cannot fail on them. Hashing the error keeps a
		// read from failing and still differs from every real digest, so it reads as «moved».
		blob = []byte("cloth-form-digest-encode-error:" + string(part) + ":" + err.Error())
	}
	sum := sha256.Sum256(blob)
	return hex.EncodeToString(sum[:])[:clothFormPartHexLen]
}

// ---- server inputs ---------------------------------------------------------------------------------

// ClothFormPieceSource is one cut piece (or cut strip) of the card — a panel of the scene.
type ClothFormPieceSource struct {
	Kind             string // "piece" | "strip"
	LineKey          string
	PiecesPerGarment int
	CutSymmetry      string
}

// ClothFormSeamSource is one CONFIRMED tech_card_seam row; the sides are the stored JSON.
type ClothFormSeamSource struct {
	SeamKey   string
	Kind      TechCardSeamKind
	Direction string
	SideA     []byte
	SideB     []byte
}

// ClothFormFoldSource is one tech_card_piece_fold row flattened to text by the store.
type ClothFormFoldSource struct {
	FoldKey string
	Body    []string
}

// ClothFormFabricSource is one roll-goods BOM line (the fabric the pieces are cut from).
type ClothFormFabricSource struct {
	LineKey    string
	Purpose    string
	Section    string
	MaterialId int64
}

// ClothFormMannequinSource is the fit model the shape is draped on; ModelId 0 = default mannequin.
type ClothFormMannequinSource struct {
	ModelId      int
	Gender       string
	Measurements map[string]int
	PoseSchema   int
	PoseSHA256   string
}

// ClothFormSources is everything the server knows that a shape depends on, loaded in one snapshot.
// Sheets/Blocks are the cloth fabric scopes (interlining excluded), as for seams and folds.
type ClothFormSources struct {
	Pieces    []ClothFormPieceSource
	Seams     []ClothFormSeamSource
	Sheets    map[string][]PatternSheetRef
	Blocks    map[string][]PieceAreaBlockRef
	Folds     []ClothFormFoldSource
	Fabric    []ClothFormFabricSource
	Mannequin ClothFormMannequinSource
}

func normKey(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

// sideKeys returns the piece line keys of a stored seam side, in anchor order. A side that does not
// decode is hashed raw: the row is corrupt, and a corrupt row must still move the digest if it changes.
func sideKeys(side []byte) []string {
	var anchors []struct {
		PieceLineKey string `json:"piece_line_key"`
	}
	if err := json.Unmarshal(side, &anchors); err != nil {
		return []string{"undecodable:" + hex.EncodeToString(sha256Bytes(side))}
	}
	out := make([]string, 0, len(anchors))
	for _, a := range anchors {
		out = append(out, normKey(a.PieceLineKey))
	}
	return out
}

func sha256Bytes(b []byte) []byte {
	sum := sha256.Sum256(b)
	return sum[:]
}

// Digest computes the server parts. Every list is sorted, keys are upper-cased, so the value depends
// on the content only — never on row ids or read order.
func (s ClothFormSources) Digest() ClothFormDigest {
	// STRUCTURE — what makes a shape belong to this garment at all: the panels (pieces, strips, how
	// many are cut, how) and the seam topology (which pieces each confirmed seam joins, its kind and
	// direction). Poses only place a piece and are not topology.
	pieces := make([][]any, 0, len(s.Pieces))
	for _, p := range s.Pieces {
		pieces = append(pieces, []any{p.Kind, normKey(p.LineKey), p.PiecesPerGarment, strings.TrimSpace(p.CutSymmetry)})
	}
	sort.Slice(pieces, func(i, j int) bool { return fmt.Sprint(pieces[i]) < fmt.Sprint(pieces[j]) })
	seamsSorted := append([]ClothFormSeamSource(nil), s.Seams...)
	sort.Slice(seamsSorted, func(i, j int) bool { return normKey(seamsSorted[i].SeamKey) < normKey(seamsSorted[j].SeamKey) })
	topology := make([][]any, 0, len(seamsSorted))
	geometry := make([][]any, 0, len(seamsSorted))
	for _, sm := range seamsSorted {
		key := normKey(sm.SeamKey)
		if sm.Kind != TechCardSeamKindPose {
			topology = append(topology, []any{key, string(sm.Kind), sm.Direction, sideKeys(sm.SideA), sideKeys(sm.SideB)})
		}
		geometry = append(geometry, []any{key, string(sm.Kind), hex.EncodeToString(sha256Bytes(sm.SideA)), hex.EncodeToString(sha256Bytes(sm.SideB))})
	}

	// PATTERN — per cloth scope, the same fingerprint the seams and areas stamp (sheet url/version +
	// block→piece links).
	scopes := map[string]bool{}
	for k := range s.Sheets {
		scopes[k] = true
	}
	for k := range s.Blocks {
		scopes[k] = true
	}
	scopeKeys := make([]string, 0, len(scopes))
	for k := range scopes {
		scopeKeys = append(scopeKeys, k)
	}
	sort.Strings(scopeKeys)
	pattern := make([][]string, 0, len(scopeKeys))
	for _, k := range scopeKeys {
		pattern = append(pattern, []string{k, PieceAreaSourceFingerprint(s.Sheets[k], s.Blocks[k])})
	}

	folds := make([][]any, 0, len(s.Folds))
	for _, f := range s.Folds {
		folds = append(folds, []any{normKey(f.FoldKey), f.Body})
	}
	sort.Slice(folds, func(i, j int) bool { return fmt.Sprint(folds[i]) < fmt.Sprint(folds[j]) })

	fabric := make([][]any, 0, len(s.Fabric))
	for _, l := range s.Fabric {
		fabric = append(fabric, []any{normKey(l.LineKey), strings.TrimSpace(l.Purpose), l.Section, l.MaterialId})
	}
	sort.Slice(fabric, func(i, j int) bool { return fmt.Sprint(fabric[i]) < fmt.Sprint(fabric[j]) })

	var mannequin any = "default"
	if m := s.Mannequin; m.ModelId > 0 {
		names := make([]string, 0, len(m.Measurements))
		for n := range m.Measurements {
			names = append(names, n)
		}
		sort.Strings(names)
		meas := make([][]any, 0, len(names))
		for _, n := range names {
			meas = append(meas, []any{n, m.Measurements[n]})
		}
		mannequin = []any{m.ModelId, m.Gender, meas, m.PoseSchema, m.PoseSHA256}
	}

	return ClothFormDigest{
		Structure: clothFormPartDigest(ClothFormPartStructure, []any{pieces, topology}),
		Pattern:   clothFormPartDigest(ClothFormPartPattern, pattern),
		Seams:     clothFormPartDigest(ClothFormPartSeams, geometry),
		Folds:     clothFormPartDigest(ClothFormPartFolds, folds),
		Fabric:    clothFormPartDigest(ClothFormPartFabric, fabric),
		Mannequin: clothFormPartDigest(ClothFormPartMannequin, mannequin),
	}
}

// ---- payload ---------------------------------------------------------------------------------------

// ClothFormPanel is one scene panel's vertex range.
type ClothFormPanel struct {
	Id          string `json:"id"`
	VertexStart int    `json:"vertex_start"`
	VertexCount int    `json:"vertex_count"`
}

// ClothFormPayload is the shape and the mesh it was computed on (layout: ClothFormFormatV1).
type ClothFormPayload struct {
	FormatVersion int
	VertexCount   int
	TriangleCount int
	Positions     []byte
	Flat          []byte
	Triangles     []byte
	Panels        []ClothFormPanel
	// Settle says how the shape was obtained. Positions only: a resting shape has zero velocity.
	Settle ClothFormSettle
}

// ClothFormSettleReason: why the solver stopped.
type ClothFormSettleReason string

const (
	// ClothFormSettleRest: the rest test held — the largest per-step vertex move stayed strictly
	// below ThresholdMm for WindowSteps steps in a row.
	ClothFormSettleRest ClothFormSettleReason = "rest"
	// ClothFormSettleStepLimit: the rest test ran but the step limit came first.
	ClothFormSettleStepLimit ClothFormSettleReason = "step_limit"
	// ClothFormSettleFixed: a fixed number of steps, no rest test (ThresholdMm and WindowSteps are 0).
	ClothFormSettleFixed ClothFormSettleReason = "fixed"
)

// ClothFormSettle is how a shape was obtained. ResidualMm is the largest per-step vertex move of the
// last accepted step, in millimetres: the smaller, the better the shape has settled. Not part of the
// input digest — two shapes of one input differ only in how far they settled.
type ClothFormSettle struct {
	Reason      ClothFormSettleReason
	ThresholdMm float64
	WindowSteps int
	Steps       int
	ResidualMm  float64
}

const (
	clothFormSettleMaxThresholdMm = 1000
	clothFormSettleMaxWindow      = 100_000
	clothFormSettleMaxSteps       = 10_000_000
	clothFormSettleMaxResidualMm  = 100_000 // 100 m, as ClothFormMaxAbsCoord
)

// ValidateClothFormSettle checks the record; the relation between ResidualMm and ThresholdMm is not
// enforced (it is the client's measurement, recorded as sent).
func ValidateClothFormSettle(st ClothFormSettle) error {
	finite := func(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }
	switch st.Reason {
	case ClothFormSettleRest, ClothFormSettleStepLimit:
		if !finite(st.ThresholdMm) || st.ThresholdMm <= 0 || st.ThresholdMm > clothFormSettleMaxThresholdMm {
			return NewFieldViolation("form.settle.threshold_mm", "out_of_range", "", fmt.Sprintf("(0, %d] mm", clothFormSettleMaxThresholdMm))
		}
		if st.WindowSteps < 1 || st.WindowSteps > clothFormSettleMaxWindow {
			return NewFieldViolation("form.settle.window_steps", "out_of_range", "", fmt.Sprintf("1..%d", clothFormSettleMaxWindow))
		}
	case ClothFormSettleFixed:
		if st.ThresholdMm != 0 || st.WindowSteps != 0 {
			return NewFieldViolation("form.settle", "not_used_by_fixed", "", "a fixed run has no threshold and no window")
		}
	default:
		return NewFieldViolation("form.settle.reason", "unsupported", string(st.Reason), "rest | step_limit | fixed")
	}
	if st.Steps < 1 || st.Steps > clothFormSettleMaxSteps {
		return NewFieldViolation("form.settle.steps", "out_of_range", "", fmt.Sprintf("1..%d", clothFormSettleMaxSteps))
	}
	if !finite(st.ResidualMm) || st.ResidualMm < 0 || st.ResidualMm > clothFormSettleMaxResidualMm {
		return NewFieldViolation("form.settle.residual_mm", "out_of_range", "", "a finite move in mm, ≥ 0")
	}
	return nil
}

// ClothFormSettleReplaces decides whether a new shape of the SAME input replaces the stored one —
// the better-settled shape wins:
//  1. a shape that reached rest beats one that did not;
//  2. two rests: the stricter threshold wins; at an equal threshold, the smaller residual move;
//  3. two non-rests (step limit or fixed): the smaller residual move;
//  4. a full tie: the new one (same quality, the newer bytes).
func ClothFormSettleReplaces(next, stored ClothFormSettle) bool {
	nRest, sRest := next.Reason == ClothFormSettleRest, stored.Reason == ClothFormSettleRest
	if nRest != sRest {
		return nRest
	}
	if nRest && next.ThresholdMm != stored.ThresholdMm {
		return next.ThresholdMm < stored.ThresholdMm
	}
	return next.ResidualMm <= stored.ResidualMm
}

// Bytes is the stored payload size.
func (p ClothFormPayload) Bytes() int { return len(p.Positions) + len(p.Flat) + len(p.Triangles) }

// ValidateClothFormPayload checks the layout, the bounds and every number. It never trusts the
// counts: each byte length is derived from them and compared.
func ValidateClothFormPayload(p *ClothFormPayload) error {
	if p.FormatVersion != ClothFormFormatV1 {
		return NewFieldViolation("form.format_version", "unsupported", "", fmt.Sprintf("only %d", ClothFormFormatV1))
	}
	v, t := p.VertexCount, p.TriangleCount
	if v < 1 || v > ClothFormMaxVertices {
		return NewFieldViolation("form.vertex_count", "out_of_range", "", fmt.Sprintf("1..%d", ClothFormMaxVertices))
	}
	if t < 1 || t > ClothFormMaxTriangles {
		return NewFieldViolation("form.triangle_count", "out_of_range", "", fmt.Sprintf("1..%d", ClothFormMaxTriangles))
	}
	if len(p.Positions) != 12*v {
		return NewFieldViolation("form.positions", "wrong_length", "", "f32 LE xyz per vertex")
	}
	if len(p.Flat) != 8*v {
		return NewFieldViolation("form.flat", "wrong_length", "", "f32 LE uv per vertex")
	}
	if len(p.Triangles) != 12*t {
		return NewFieldViolation("form.triangles", "wrong_length", "", "u32 LE × 3 per triangle")
	}
	if err := checkFloats("form.positions", p.Positions); err != nil {
		return err
	}
	if err := checkFloats("form.flat", p.Flat); err != nil {
		return err
	}
	for i := range t {
		a := binary.LittleEndian.Uint32(p.Triangles[12*i:])
		b := binary.LittleEndian.Uint32(p.Triangles[12*i+4:])
		c := binary.LittleEndian.Uint32(p.Triangles[12*i+8:])
		if a >= uint32(v) || b >= uint32(v) || c >= uint32(v) {
			return NewFieldViolation(fmt.Sprintf("form.triangles[%d]", i), "index_out_of_range", "", "")
		}
		if a == b || b == c || a == c {
			return NewFieldViolation(fmt.Sprintf("form.triangles[%d]", i), "degenerate", "", "")
		}
	}
	if len(p.Panels) < 1 || len(p.Panels) > ClothFormMaxPanels {
		return NewFieldViolation("form.panels", "out_of_range", "", fmt.Sprintf("1..%d panels", ClothFormMaxPanels))
	}
	seen := make(map[string]bool, len(p.Panels))
	next := 0
	for i := range p.Panels {
		pn := &p.Panels[i]
		field := fmt.Sprintf("form.panels[%d]", i)
		pn.Id = strings.TrimSpace(pn.Id)
		if pn.Id == "" {
			return NewFieldViolation(field+".id", "required", "", "")
		}
		if err := checkClothFormText(field+".id", pn.Id, clothFormPanelIdMaxLen); err != nil {
			return err
		}
		if seen[pn.Id] {
			return NewFieldViolation(field+".id", "duplicate", pn.Id, "")
		}
		seen[pn.Id] = true
		// Contiguous and in order: panel i starts where panel i-1 ended; the last ends at V.
		if pn.VertexStart != next || pn.VertexCount < 1 || pn.VertexCount > v-next {
			return NewFieldViolation(field, "not_contiguous", "", "panels cover [0, vertex_count) in order")
		}
		next += pn.VertexCount
	}
	if next != v {
		return NewFieldViolation("form.panels", "not_contiguous", "", "panels cover [0, vertex_count) in order")
	}
	return ValidateClothFormSettle(p.Settle)
}

func checkFloats(field string, b []byte) error {
	for i := 0; i+4 <= len(b); i += 4 {
		f := float64(math.Float32frombits(binary.LittleEndian.Uint32(b[i:])))
		if math.IsNaN(f) || math.IsInf(f, 0) || math.Abs(f) > ClothFormMaxAbsCoord {
			return NewFieldViolation(fmt.Sprintf("%s[%d]", field, i/4), "not_finite_or_out_of_range", "", "")
		}
	}
	return nil
}

// ---- reads and writes ------------------------------------------------------------------------------

// ClothFormRead asks for the best shape of a slot, judged against today's inputs and this build.
type ClothFormRead struct {
	Slot  ClothFormSlot
	Build ClothFormBuild
}

// ValidateClothFormRead normalises the build in place.
func ValidateClothFormRead(in *ClothFormRead) error {
	if err := ValidateClothFormSlot(in.Slot); err != nil {
		return err
	}
	return NormalizeClothFormBuild(&in.Build)
}

// ClothFormSave stores a shape. ComputedOnToken is the current_token the client took BEFORE it read
// the card data the shape was computed on (token first, data second: a race then marks the shape
// stale, never fresh).
type ClothFormSave struct {
	Slot            ClothFormSlot
	Build           ClothFormBuild
	ComputedOnToken string
	Form            ClothFormPayload
	By              string
}

// ValidateClothFormSave checks everything that needs no database and returns the parsed token digest.
func ValidateClothFormSave(in *ClothFormSave) (ClothFormDigest, error) {
	if err := ValidateClothFormSlot(in.Slot); err != nil {
		return ClothFormDigest{}, err
	}
	if err := NormalizeClothFormBuild(&in.Build); err != nil {
		return ClothFormDigest{}, err
	}
	slot, d, err := ParseClothFormToken(in.ComputedOnToken)
	if err != nil {
		return ClothFormDigest{}, err
	}
	if slot != in.Slot {
		return ClothFormDigest{}, NewFieldViolation("computed_on_token", "token_slot_mismatch", "", "the token belongs to another card, size or mannequin")
	}
	if err := ValidateClothFormPayload(&in.Form); err != nil {
		return ClothFormDigest{}, err
	}
	return d, nil
}

// ClothFormRecord is one stored shape. Form carries the bytes only when the store loaded them.
type ClothFormRecord struct {
	Slot         ClothFormSlot
	Digest       ClothFormDigest
	BuildDigest  string
	Build        ClothFormBuild
	Form         ClothFormPayload
	PayloadBytes int
	SavedBy      string
	SavedAt      time.Time
}

// ClothFormResult answers both a read and a save. CurrentToken is always today's input; Form is nil
// when State is none. FormToken is the input the returned shape was computed on.
type ClothFormResult struct {
	State        ClothFormState
	CurrentToken string
	Form         *ClothFormRecord
	FormToken    string
	StaleReasons []ClothFormPart
	// KeptExisting (save only): a better-settled shape of the same input was already stored, so the
	// sent one was not written (ClothFormSettleReplaces). Form describes the stored one.
	KeptExisting bool
}

// JudgeClothForm decides the state of one stored shape against today's digest and build digest:
// fresh, stale with the moved parts, or unusable (ok = false).
func JudgeClothForm(stored ClothFormDigest, storedBuild string, storedFormat int, current ClothFormDigest, currentBuild string) (ClothFormState, []ClothFormPart, bool) {
	if storedFormat != ClothFormFormatV1 || stored.Structure != current.Structure {
		return ClothFormStateNone, nil, false
	}
	moved := stored.Moved(current)
	if storedBuild != currentBuild {
		moved = append(moved, ClothFormPartBuild)
	}
	if len(moved) == 0 {
		return ClothFormStateFresh, nil, true
	}
	return ClothFormStateStale, moved, true
}
