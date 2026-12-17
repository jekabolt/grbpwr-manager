package techcard

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
	"github.com/shopspring/decimal"
)

// ПЛОЩАДИ ДЕТАЛЕЙ КРОЯ (Ф0, 0297) — the store half.
//
// The safety property is the one 0280 established and this table inherits verbatim: THE CLIENT NEVER
// SUPPLIES THE FINGERPRINT. It sends the areas it measured and the list of sheets it measured them
// from; the server looks those sheets up in its own tech_card_size_pattern rows, refuses a list that
// does not match the scope's current membership, and computes the fingerprint from what IT found.
//
// The write is a FULL REPLACE OF ONE SCOPE, never of the card. A card's fabrics are parsed
// independently (the pack downloads what it can and reports the rest as warnings), so a card-wide
// replace would let a failed lining download delete a perfectly good main-fabric measurement — and
// delete it silently, on an action the operator thinks of as «refresh».

// GetTechCardPieceAreas returns a card's stored areas grouped by fabric scope, with staleness
// already resolved against today's sheets.
//
// A card with no rows is not an error and not an empty measurement: the reader must turn a missing
// scope into «nobody has measured this fabric», which is a different sentence — and a different
// next action — from «this fabric needs no cloth».
func (s *Store) GetTechCardPieceAreas(ctx context.Context, techCardID int) (map[string]entity.PieceAreaScope, error) {
	rows, err := storeutil.QueryListNamed[entity.PieceAreaRow](ctx, s.DB, `
		SELECT id, tech_card_id, scope_key, piece_line_key, size_id, area_cm2, perimeter_cm,
		       contour_layer, seam_allowance_mm, hulled, ambiguous_pick,
		       sheet_fingerprint, parsed_by, parsed_at
		FROM tech_card_piece_area
		WHERE tech_card_id = :id
		ORDER BY scope_key, piece_line_key, size_key`, map[string]any{"id": techCardID})
	if err != nil {
		return nil, fmt.Errorf("load piece areas of tech card %d: %w", techCardID, err)
	}
	if len(rows) == 0 {
		return map[string]entity.PieceAreaScope{}, nil
	}
	lines, err := loadRollGoodsLines(ctx, s.DB, techCardID)
	if err != nil {
		return nil, err
	}
	current, err := s.scopeFingerprints(ctx, s.DB, techCardID, lines)
	if err != nil {
		return nil, err
	}
	out := make(map[string]entity.PieceAreaScope, len(current))
	for _, r := range rows {
		sc := out[r.ScopeKey]
		sc.ScopeKey = r.ScopeKey
		sc.Rows = append(sc.Rows, r)
		sc.CurrentFingerprint = current[r.ScopeKey]
		// STALE АГРЕГИРУЕТСЯ ЧЕРЕЗ OR, А НЕ ПЕРЕЗАПИСЫВАЕТСЯ ПОСЛЕДНЕЙ СТРОКОЙ. Одна транзакция
		// пишет весь скоуп одним отпечатком, так что разнобой означать может только повреждение —
		// но если он всё же случился, вердикт обязан быть «устарело», а не «зависит от того, какая
		// строка легла последней». Осторожность здесь стоит одного «||».
		sc.Stale = sc.Stale || current[r.ScopeKey] != r.SheetFingerprint
		out[r.ScopeKey] = sc
	}
	preferLineScopedAreaSets(out, lines)
	return out, nil
}

// preferLineScopedAreaSets applies the same whole-artifact precedence as sheets and aliases. Area
// rows already arrive grouped by their stored scope_key, so no rebucketing is needed: when the
// singleton interlining line has a non-empty line set, its legacy purpose set is simply invisible.
func preferLineScopedAreaSets(byScope map[string]entity.PieceAreaScope, lines []entity.RollGoodsLine) {
	for _, line := range lines {
		legacyScope, ok := entity.LegacyInterliningPurposeScope(line, lines)
		if !ok {
			continue
		}
		lineScope := entity.EffectiveFabricScopeKey(line)
		if scoped, found := byScope[lineScope]; found && len(scoped.Rows) > 0 {
			delete(byScope, legacyScope)
		}
	}
}

// GetTechCardDerivedCostInputsDigest fingerprints the cost inputs appended to COSTING: measured
// piece areas, recipe piece→fabric assignments, and the resolved per-piece fusible (Ф-П/L11).
//
// BOTH SIDES CALL THIS ONE FUNCTION — the card read (which puts the token on the entity) and the
// write path that stamps a fresh COSTING approval (which has only the payload, and the payload
// cannot contain either half). A second implementation on the read side is what the comment inside
// warns against: it would produce a different token about the same set, i.e. a signature stale from
// birth that nothing can clear.
//
// Empty means «neither exists», which the projection turns into «append nothing» — see
// entity.DerivedCostInputsDigest for why that is load-bearing rather than an optimisation.
func (s *Store) GetTechCardDerivedCostInputsDigest(ctx context.Context, techCardID int) (string, error) {
	areas, err := s.GetTechCardPieceAreas(ctx, techCardID)
	if err != nil {
		return "", err
	}
	// ОДНА РЕАЛИЗАЦИЯ НА ОБЕ СТОРОНЫ, И ЭТО НЕ АККУРАТНОСТЬ, А УСЛОВИЕ РАБОТОСПОСОБНОСТИ.
	//
	// Токен обязан совпасть у записи и у чтения, иначе подпись КОСТИНГ становится устаревшей сразу
	// после проставления и погасить её нечем. Соблазн посчитать его на чтении из уже загруженных
	// структур ловушечен: чтение рецепта НЕ выбирает piece_line_key/bom_line_key (это поля провода,
	// db:"-"), так что Go-версия увидела бы «#id», а SQL-версия — настоящие line_key. Два разных
	// токена об одном и том же множестве.
	//
	// Отбор пер-детальных строк повторяет entity.IsPieceMaterialAssignment: piece_id ЛИБО легаси
	// piece_index. Взять только piece_id значило бы, что на легаси-строке предикат денег и предикат
	// подписи расходятся — деньги её пропускают, подпись не видит.
	//
	// АРХИВНЫЕ КОЛОРВЕИ ИСКЛЮЧЕНЫ ТЕМ ЖЕ ФИЛЬТРОМ, ЧТО И В ЧТЕНИИ КАРТОЧКИ (lifecycle_status <> 4):
	// расчёт их не видит, и токен, который бы их видел, объявлял бы подпись изменившейся из-за
	// колорвея, не влияющего ни на одно число.
	//
	// ПИН АРТИКУЛА ВХОДИТ В ТОКЕН, потому что оценка берёт у пришпиленного артикула И ЦЕНУ, И ШИРИНУ:
	// перешпилить деталь на другой рулон значит переоценить изделие, и подпись обязана это увидеть.
	//
	// ГЕОМЕТРИЯ АРТИКУЛА (ширина, кромка, единица) ВХОДИТ ПО ТОЙ ЖЕ ПРИЧИНЕ, хотя живёт в каталоге, а
	// не на карточке: норма — это площадь, делённая на РАСКРОЙНУЮ ширину, так что правка ширины или
	// кромки в справочнике переоценивает изделие, ничего не трогая в карточке. Подпись, не увидевшая
	// этого, осталась бы зелёной над другим числом.
	//
	// ЦЕНА артикула сюда НЕ входит — сознательно и с известной дырой. Каталожная цена пина не
	// заморожена и сегодня (см. слепок релиза), а хешировать её здесь значило бы устаревание подписи
	// КОСТИНГ у всех карточек, где этот артикул, при каждой переоценке справочника. Это решение
	// владельца, а не разработчика; до него дыра остаётся ровно там, где была.
	//
	// РАЗМЕТКА ДУБЛИРОВАНИЯ (0304) ВХОДИТ В ТОКЕН ВМЕСТЕ С ЭТАЛОНОМ ПРИПУСКА, и последнее — не
	// перестраховка. Режим решает, умножается ли контур на площадь или на ширину полосы (разница в
	// разы), ширина — во сколько именно, а у режима «по припуску» ширину даёт эталон, который живёт
	// ВНЕ карточки: в настройках цеха. Правка цехового припуска 10 → 20 мм удваивает стоимость
	// клеевой на каждой такой детали КАЖДОЙ карточки, не трогая ни одной из них, — ровно тот случай,
	// ради которого в токен уже входит геометрия артикула из справочника.
	//
	// Эталон подставляется КАСКАДОМ и только там, где он на что-то влияет: карточка → цех, и только
	// у ПОЛОСЫ БЕЗ СВОЕГО ЧИСЛА. До 0328 то же самое условие писалось как fusing_mode =
	// 'seam_allowance' — отдельный режим, различавшийся с 'strip' лишь тем, названо ли число; режим
	// снят, условие стало двухколоночным, а смысл остался прежний: эталон входит в подпись ровно
	// тогда, когда ширину полосы задаёт он. Хешировать его безусловно значило бы устаревать подписи
	// карточек, где клеевой нет вовсе. `ws.id = 1` — синглтон, закреплённый chk_workshop_settings_singleton (0272);
	// LEFT JOIN, потому что ненастроенный цех — законное состояние и строки может не быть.
	//
	// pieces_per_garment ВХОДИТ В ТОКЕН, потому что Ф1 умножает на него площадь одного контура:
	// правка «этой детали идёт две» меняет себестоимость, и подпись обязана это увидеть. Он уже
	// хешируется в CONSTRUCTION, но подпись КОСТИНГ — про другое утверждение и своей зависимости
	// делегировать не может.
	rows, err := storeutil.QueryListNamed[struct {
		ColorwayId       int    `db:"colorway_id"`
		PieceKey         string `db:"piece_key"`
		BomKey           string `db:"bom_key"`
		PiecesPerGarment int    `db:"pieces_per_garment"`
		PinnedMaterialId int64  `db:"pinned_material_id"`
		ArticleGeometry  string `db:"article_geometry"`
		FusingMarking    string `db:"fusing_marking"`
	}](ctx, s.DB, `
		SELECT u.colorway_id,
		       COALESCE(p.line_key, CONCAT('#', COALESCE(u.piece_id, 0)), '') AS piece_key,
		       COALESCE(b.line_key, CONCAT('#', COALESCE(u.bom_item_id, 0)), '') AS bom_key,
		       COALESCE(p.pieces_per_garment, 0) AS pieces_per_garment,
		       COALESCE(u.material_id, 0) AS pinned_material_id,
		       IF(p.fusing_mode IS NULL, '', CONCAT_WS('|',
		           p.fusing_mode,
		           COALESCE(p.fusing_width_mm, ''),
		           IF(p.fusing_mode = 'strip' AND p.fusing_width_mm IS NULL,
		              COALESCE(tc.required_seam_allowance_mm, ws.default_seam_allowance_mm, ''),
		              '')
		       )) AS fusing_marking,
		       CONCAT_WS('|',
		           COALESCE(NULLIF(fa.width_cm, 0), m.fabric_width, ''),
		           COALESCE(fa.selvedge_cm, ''),
		           COALESCE(m.unit, '')
		       ) AS article_geometry
		FROM tech_card_colorway_usage u
		JOIN product c ON c.id = u.colorway_id AND c.style_id = :id AND c.lifecycle_status <> 4
		LEFT JOIN tech_card_piece p ON p.id = u.piece_id
		LEFT JOIN tech_card_bom_item b ON b.id = u.bom_item_id
		LEFT JOIN material m ON m.id = COALESCE(NULLIF(u.material_id, 0), b.material_id)
		LEFT JOIN material_fabric_attr fa ON fa.material_id = m.id
		LEFT JOIN tech_card tc ON tc.id = :id
		LEFT JOIN workshop_settings ws ON ws.id = 1
		WHERE u.piece_id IS NOT NULL OR u.piece_index IS NOT NULL`, map[string]any{"id": techCardID})
	if err != nil {
		return "", fmt.Errorf("load piece→fabric assignments of tech card %d: %w", techCardID, err)
	}
	assignments := make([]entity.PieceFabricAssignment, 0, len(rows))
	for _, r := range rows {
		assignments = append(assignments, entity.PieceFabricAssignment{
			ColorwayKey:      r.ColorwayId,
			PieceKey:         r.PieceKey,
			BomKey:           r.BomKey,
			PiecesPerGarment: r.PiecesPerGarment,
			PinnedMaterialId: r.PinnedMaterialId,
			ArticleGeometry:  r.ArticleGeometry,
			FusingMarking:    r.FusingMarking,
		})
	}
	// The selected INTERLINING line lives on the piece itself and may have no duplicate recipe row.
	// It changes costing only when the card has a CHOICE of fusibles. With one interlining line the
	// selection was already implicit before L11, so adding these rows would stale every measured
	// single-line card's COSTING approval on deploy without changing one computed number.
	interliningLineCount := 0
	var fusingAssignments []entity.PieceFabricAssignment
	if len(areas) > 0 {
		interliningLineCount, err = storeutil.QueryCountNamed(ctx, s.DB, `
			SELECT COUNT(*)
			FROM tech_card_bom_item
			WHERE tech_card_id = :id AND section = 'interlining'`, map[string]any{"id": techCardID})
		if err != nil {
			return "", fmt.Errorf("count interlining BOM lines of tech card %d: %w", techCardID, err)
		}
	}
	if interliningLineCount > 1 {
		fusingRows, err := storeutil.QueryListNamed[struct {
			PieceKey         string `db:"piece_key"`
			FusingBomKey     string `db:"fusing_bom_key"`
			PiecesPerGarment int    `db:"pieces_per_garment"`
			FusingMarking    string `db:"fusing_marking"`
		}](ctx, s.DB, `
			SELECT COALESCE(p.line_key, CONCAT('#', p.id)) AS piece_key,
			       COALESCE(b.line_key, CONCAT('#', p.fusing_bom_item_id)) AS fusing_bom_key,
			       COALESCE(p.pieces_per_garment, 0) AS pieces_per_garment,
			       IF(p.fusing_mode IS NULL, '', CONCAT_WS('|',
			           p.fusing_mode,
			           COALESCE(p.fusing_width_mm, ''),
			           IF(p.fusing_mode = 'strip' AND p.fusing_width_mm IS NULL,
			              COALESCE(tc.required_seam_allowance_mm, ws.default_seam_allowance_mm, ''),
			              '')
			       )) AS fusing_marking
			FROM tech_card_piece p
			JOIN tech_card_bom_item b ON b.id = p.fusing_bom_item_id
			LEFT JOIN tech_card tc ON tc.id = p.tech_card_id
			LEFT JOIN workshop_settings ws ON ws.id = 1
			WHERE p.tech_card_id = :id AND p.fused = 1 AND p.fusing_bom_item_id IS NOT NULL`,
			map[string]any{"id": techCardID})
		if err != nil {
			return "", fmt.Errorf("load piece→fusing assignments of tech card %d: %w", techCardID, err)
		}
		for _, r := range fusingRows {
			fusingAssignments = append(fusingAssignments, entity.PieceFabricAssignment{
				PieceKey: r.PieceKey, FusingBomKey: r.FusingBomKey,
				PiecesPerGarment: r.PiecesPerGarment, FusingMarking: r.FusingMarking,
			})
		}
	}
	return entity.DerivedCostInputsDigestWithFusing(
		areas, assignments, fusingAssignments, interliningLineCount), nil
}

// scopeFingerprints computes TODAY's source fingerprint for every fabric scope of a card — sheets
// AND блок→деталь links, because both are what the measurement was derived from.
//
// A scope with no sheets simply does not appear: its stored areas then compare against "" and read
// as stale, which is the honest answer — the files they were measured from are gone.
func (s *Store) scopeFingerprints(ctx context.Context, db dependency.DB, techCardID int, lines []entity.RollGoodsLine) (map[string]string, error) {
	byScope, err := scopeSheetRefs(ctx, db, techCardID, lines)
	if err != nil {
		return nil, err
	}
	blocks, err := scopeBlockRefs(ctx, db, techCardID, lines)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(byScope))
	for k, refs := range byScope {
		out[k] = entity.PieceAreaSourceFingerprint(refs, blocks[k])
	}
	return out, nil
}

// scopeSheetRefs loads a card's pattern sheets bucketed by the ТКАНЬ they address.
//
// СШИВАЮТСЯ ОНИ С ЛИЧНОСТЬЮ ТКАНИ, А НЕ С ВЕДРОМ ЗАПИСИ (entity.FabricScopeIdentity). Ключ, под
// которым площади ХРАНЯТСЯ, приходит от клиента, а клиент группирует по сегодняшнему BOM
// (bom-purpose.ts scopeKeyOfBinding); сверять с ним то, что назвала сама запись, значит сравнивать
// разные вопросы — и на разобранной по назначениям карточке они расходятся молча.
func scopeSheetRefs(ctx context.Context, db dependency.DB, techCardID int, lines []entity.RollGoodsLine) (map[string][]entity.PatternSheetRef, error) {
	sheets, err := storeutil.QueryListNamed[patternSheetRow](ctx, db, patternSheetsQuery,
		map[string]any{"id": techCardID})
	if err != nil {
		return nil, fmt.Errorf("load pattern sheets of tech card %d: %w", techCardID, err)
	}
	return sheetRefsByScope(sheets, lines), nil
}

// sheetRefsByScope buckets sheet rows by the fabric they address — the rule of scopeSheetRefs, for
// rows read from the table or taken from a card read's answer.
func sheetRefsByScope(sheets []patternSheetRow, lines []entity.RollGoodsLine) map[string][]entity.PatternSheetRef {
	artifacts := make([]entity.FabricArtifact[entity.PatternSheetRef], 0, len(sheets))
	for _, sh := range sheets {
		artifacts = append(artifacts, entity.FabricArtifact[entity.PatternSheetRef]{
			FabricPurpose: sh.FabricPurpose,
			BomLineKey:    sh.BomLineKey,
			Value: entity.PatternSheetRef{
				LineKey: sh.LineKey, URL: sh.URL, Version: sh.Version,
			},
		})
	}
	out := entity.PreferredFabricArtifactsByScope(artifacts, lines)
	addLegacyInterliningPurposeBuckets(out, lines)
	return out
}

// addLegacyInterliningPurposeBuckets keeps stored purpose-keyed measurements/indexes fresh for the
// one unambiguous legacy case. PreferredFabricArtifactsByScope has already selected exactly one
// complete source set under the line identity; this compatibility bucket is an exact copy, never a
// merge of line and legacy refs.
//
// This deliberately replaces raw COALESCE-key duplication. A line-only binding of an ordinary
// sorted FABRIC/LINING line has a raw line bucket and a purpose identity, but the line bucket is not
// a live scope and must not make area/index writes under scope_key=<line> look valid.
func addLegacyInterliningPurposeBuckets[T any](byScope map[string][]T, lines []entity.RollGoodsLine) {
	for _, line := range lines {
		lineScope := entity.EffectiveFabricScopeKey(line)
		legacyScope, ok := entity.LegacyInterliningPurposeScope(line, lines)
		if !ok || lineScope == "" || legacyScope == "" || len(byScope[lineScope]) == 0 {
			continue
		}
		byScope[legacyScope] = append([]T(nil), byScope[lineScope]...)
	}
}

// scopeBlockRefs loads a card's блок→деталь links, bucketed by the ТКАНЬ they address. A link whose
// piece is gone does not appear (the FK cascades it away), which is exactly the event the
// fingerprint has to notice.
//
// ГРУППИРОВКА ИДЁТ НЕ ПО ХРАНИМОМУ scope_key, И ЭТО ТА САМАЯ ПОЧИНКА. Генерируемая колонка держит
// ВЕДРО УНИКАЛЬНОСТИ — то, что назвала сама связь, — а связь, заведённая до разбора карточки,
// называет СТРОКУ и называет её навсегда (чтение отдаёт обе половины, клиент возвращает их как
// есть). Карточка, у которой строку потом разложили в назначение, держала девять привязанных блоков
// под ключом строки, тогда как площади и деньги спрашивали про «main»: доказательство полноты
// находило пустоту и отвечало «блоки не привязаны» — на карточке, где привязано всё.
func scopeBlockRefs(ctx context.Context, db dependency.DB, techCardID int, lines []entity.RollGoodsLine) (map[string][]entity.PieceAreaBlockRef, error) {
	rows, err := storeutil.QueryListNamed[pieceBlockRow](ctx, db, `
		SELECT COALESCE(a.bom_line_key, '') AS bom_line_key,
		       COALESCE(a.fabric_purpose, '') AS fabric_purpose,
		       a.block_name,
		       COALESCE(p.line_key, '') AS piece_line_key
		FROM tech_card_piece_dxf_block a
		JOIN tech_card_piece p ON p.id = a.piece_id
		WHERE a.tech_card_id = :id`, map[string]any{"id": techCardID})
	if err != nil {
		return nil, fmt.Errorf("load dxf block links of tech card %d: %w", techCardID, err)
	}
	return blockRefsByScope(rows, lines), nil
}

// pieceBlockRow is one DXF block → piece link as scopeBlockRefs reads it (NULLs as "").
type pieceBlockRow struct {
	BomLineKey    string `db:"bom_line_key"`
	FabricPurpose string `db:"fabric_purpose"`
	BlockName     string `db:"block_name"`
	PieceLineKey  string `db:"piece_line_key"`
}

// blockRefsByScope buckets block links by the fabric they address — the rule of scopeBlockRefs, for
// rows read from the table or taken from a card read's answer.
func blockRefsByScope(rows []pieceBlockRow, lines []entity.RollGoodsLine) map[string][]entity.PieceAreaBlockRef {
	artifacts := make([]entity.FabricArtifact[entity.PieceAreaBlockRef], 0, len(rows))
	for _, r := range rows {
		artifacts = append(artifacts, entity.FabricArtifact[entity.PieceAreaBlockRef]{
			FabricPurpose: r.FabricPurpose,
			BomLineKey:    r.BomLineKey,
			Value: entity.PieceAreaBlockRef{
				BlockName: r.BlockName, PieceLineKey: r.PieceLineKey,
			},
		})
	}
	out := entity.PreferredFabricArtifactsByScope(artifacts, lines)
	addLegacyInterliningPurposeBuckets(out, lines)
	return out
}

// sizeCoverageDiff returns "" when every measured piece covers the range in one of the two legal
// forms, and a readable description of the first violations otherwise.
//
// Legal forms, and nothing between them:
//   - EXACTLY ONE row with no size — the piece does not grade and enters every size whole;
//   - one row per size of the declared range — the piece grades.
//
// A mixture (a sizeless row AND sized rows for the same piece) is not a partial answer: it is two
// contradicting statements about the piece, and picking either one would be inventing the operator's
// intent.
//
// КАКУЮ ИЗ ДВУХ ФОРМ ВЫБРАТЬ — эта функция не решает и решать не может: она видит только замер.
// Деталь, ПОМЕЧЕННУЮ безразмерной (ungraded, 0302), первая форма обязывает — это проверяет
// ungradedPieceSizedDiff рядом, и вызывается он РАНЬШЕ. Читать этот комментарий как «законны обе
// формы для любой детали» больше нельзя.
func sizeCoverageDiff(sizesByPiece map[string]map[int]bool, cardSizes []int) string {
	var problems []string
	pieces := make([]string, 0, len(sizesByPiece))
	for p := range sizesByPiece {
		pieces = append(pieces, p)
	}
	sort.Strings(pieces)
	for _, p := range pieces {
		got := sizesByPiece[p]
		// sizeless — «есть строка без размера» (size_id = 0), то есть свойство ЗАМЕРА. Не путать с
		// ungraded, свойством САМОЙ детали: первое — что прислали, второе — что карточка утверждает.
		// Разъехаться они могут в обе стороны, и именно поэтому проверок две.
		sizeless := got[0]
		sized := len(got) - boolToInt(sizeless)
		switch {
		case sizeless && sized > 0:
			problems = append(problems, p+": measured both with and without a size")
		case sizeless:
			// One sizeless row is a complete answer by itself.
		case len(cardSizes) == 0:
			problems = append(problems, p+": the card declares no size range, so a sized measurement cannot be complete")
		default:
			var missing []string
			for _, s := range cardSizes {
				if !got[s] {
					missing = append(missing, fmt.Sprintf("%d", s))
				}
			}
			if len(missing) > 0 {
				problems = append(problems, p+": missing sizes "+strings.Join(missing, ", "))
			}
		}
	}
	return strings.Join(problems, "; ")
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ungradedPieceSizedDiff returns "" when no piece the card DECLARES ungraded (UNI, 0302) was measured
// per size, and a readable Russian description of the offenders otherwise. Ключи те же
// (uppercase line_key), что и у sizeCoverageDiff, — сравнение идёт по одному и тому же замеру.
//
// ПРОВЕРКА ОДНОСТОРОННЯЯ, И ЭТО НЕ ПОЛОВИНА ПРАВИЛА. Пометка UNI значит «второго контура у детали не
// существует», поэтому пер-размерный замер помеченной детали — это либо замер не той детали, либо
// устаревшая пометка; в обоих случаях число, которое сохранилось бы молча, отвечает не на тот
// вопрос. Обратное же — безразмерная строка у НЕПОМЕЧЕННОЙ детали — остаётся законным: поле
// появилось позже всех живых карточек и на них стоит по умолчанию false, так что запрет второй
// стороны сделал бы неспасаемой каждую карточку, замеренную до 0302, ничего при этом не узнав.
//
// Деталь называется по ИМЕНИ, а не по line_key: этот отказ читает человек, который открыл вкладку и
// видит там «карман», а не 26 символов ULID. Ключ остаётся в тексте лишь как запасное имя для
// детали, у которой имени нет.
func ungradedPieceSizedDiff(sizesByPiece map[string]map[int]bool, ungradedNames map[string]string) string {
	var problems []string
	pieces := make([]string, 0, len(sizesByPiece))
	for p := range sizesByPiece {
		pieces = append(pieces, p)
	}
	sort.Strings(pieces)
	for _, p := range pieces {
		name, ok := ungradedNames[p]
		if !ok {
			continue
		}
		got := sizesByPiece[p]
		if sized := len(got) - boolToInt(got[0]); sized == 0 {
			continue
		}
		if name == "" {
			name = p
		}
		problems = append(problems, fmt.Sprintf("“%s”: the piece is marked ungraded (UNI), but the measurement came in by size", name))
	}
	return strings.Join(problems, "; ")
}

// ВТОРАЯ ПОЛОВИНА ТОГО ЖЕ ПРАВИЛА, НА ДРУГОМ КОНЦЕ ВРЕМЕНИ.
//
// Отказ выше стоит на записи ПЛОЩАДЕЙ и ловит «меряем по размерам деталь, помеченную UNI». Но
// пометка ставится не там: она приезжает сохранением КАРТОЧКИ, и порядок действий может быть
// обратным — сначала деталь честно перемерили по всему ряду, потом кто-то поставил галочку. Замер
// при этом не переписывается и не устаревает: строки лежат, отпечаток источника прежний, «пересчёт»
// никто не просит.
//
// Что получается дальше — не косметика. entity.AreaEstimateNorm читает площади по размеру и берёт
// безразмерную строку ТОЛЬКО как фолбэк («деталь входит в каждый размер целиком»), поэтому карточка
// продолжает считать норму по РАЗНЫМ площадям на разных размерах, утверждая при этом обратное.
// Карточка внутренне противоречива, ничто не помечено stale, а релиз это противоречие замораживает в
// снапшот и уносит в цех.
//
// Поэтому переход false → true запрещён, пока у детали лежат пер-размерные строки. Запрещён именно
// ПЕРЕХОД: карточка, где флаг как был false, так и остался, не проверяется вовсе (это весь живой
// массив), а обратный переход true → false законен — он возвращает деталь в состояние, в котором
// пер-размерные замеры и есть правильная форма.
//
// СЕРВЕР НИЧЕГО НЕ УДАЛЯЕТ. Площади — измеренная геометрия, а не производное значение; стереть их
// задним числом ради того, чтобы галочка встала, значит потерять работу человека с лекалами и молча
// оставить норму без входных данных. Порядок — обратный: сначала перемерить, потом помечать.

// lockTechCardRow takes the card row's write lock without changing it. Единственная цель — чтобы
// путь, который правит ДЕТЕЙ карточки, и путь, который правит площади, встали в очередь на одной
// строке; см. довод в SaveTechCardPieceAreas.
func lockTechCardRow(ctx context.Context, db dependency.DB, techCardID int) error {
	if _, err := storeutil.QueryNamedOne[struct {
		Id int `db:"id"`
	}](ctx, db, `SELECT id FROM tech_card WHERE id = :id FOR UPDATE`,
		map[string]any{"id": techCardID}); err != nil {
		return fmt.Errorf("lock tech card %d: %w", techCardID, err)
	}
	return nil
}

// sizedAreaRow is one stored area that names a size, with the bucket it was written into.
type sizedAreaRow struct {
	PieceLineKey string `db:"piece_line_key"`
	ScopeKey     string `db:"scope_key"`
}

// sizedAreaPieceKeys returns the line keys (uppercase, как они лежат в таблице) деталей карточки, у
// которых есть ХОТЯ БЫ одна площадь, привязанная к размеру, — но ТОЛЬКО в живых скоупах ткани.
func sizedAreaPieceKeys(ctx context.Context, db dependency.DB, techCardID int) (map[string]bool, error) {
	rows, err := storeutil.QueryListNamed[sizedAreaRow](ctx, db, `
		SELECT DISTINCT piece_line_key, scope_key
		FROM tech_card_piece_area
		WHERE tech_card_id = :id AND size_id IS NOT NULL`,
		map[string]any{"id": techCardID})
	if err != nil {
		return nil, fmt.Errorf("load sized piece areas of tech card %d: %w", techCardID, err)
	}
	lines, err := loadRollGoodsLines(ctx, db, techCardID)
	if err != nil {
		return nil, err
	}
	return livePieceKeysOfSizedAreas(rows, lines), nil
}

// livePieceKeysOfSizedAreas keeps only the sized areas whose scope STILL resolves to cloth on the
// card, and returns the pieces they belong to.
//
// ОТКАЗЫВАТЬ МОЖНО ТОЛЬКО ТЕМ, ЧТО ЧЕЛОВЕК В СОСТОЯНИИ ПОЧИНИТЬ. SaveTechCard rekeys one-destination
// scope moves in the SAME transaction as the BOM edit, but it never deletes: a split, a merge into an
// occupied scope and a bucket the BOM no longer exposes stay PARKED under their old key so a re-sort
// back restores them. This guard must not turn a parked bucket into a permanent UNI blocker: a dead
// scope cannot be replaced through the side RPC and the operator has no direct delete action.
//
// А главное — такие строки ничего и не ломают: entity.AreaEstimateNorm спрашивает площади по ключу
// ЖИВОЙ строки (dto.slotAreaEstimate считает его как EffectiveFabricScopeKey(строка)),
// поэтому мёртвое ведро не питает ни одну норму. Противоречие, ради которого стоит гард, физически
// не может из него возникнуть.
//
// Живой набор считается ровно тем же выражением, что и у читателя нормы, — иначе гард охранял бы
// один ключ, а норма читала другой, и мы бы вернулись к «ведро против личности» (0267), только на
// третьей таблице. Сравнение дословное: назначения — закрытый нижний регистр, ключи строк —
// заглавные ULID'ы на входе, обе стороны считает одна функция.
func livePieceKeysOfSizedAreas(rows []sizedAreaRow, lines []entity.RollGoodsLine) map[string]bool {
	live := make(map[string]bool, len(lines))
	areaScopes := make(map[string]bool, len(rows))
	for _, r := range rows {
		areaScopes[strings.TrimSpace(r.ScopeKey)] = true
	}
	for _, l := range lines {
		keys := entity.FabricScopeReadKeys(l, lines)
		if len(keys) == 0 {
			continue
		}
		live[keys[0]] = true
		// A stored line-scoped area set suppresses the legacy purpose fallback wholesale.
		if len(keys) > 1 && !areaScopes[keys[0]] {
			live[keys[1]] = true
		}
	}
	out := make(map[string]bool, len(rows))
	for _, r := range rows {
		if !live[strings.TrimSpace(r.ScopeKey)] {
			continue
		}
		if k := strings.ToUpper(strings.TrimSpace(r.PieceLineKey)); k != "" {
			out[k] = true
		}
	}
	return out
}

// ungradedFlipKeys returns the pieces of THIS payload that turn the UNI flag ON, as uppercase line
// key → index in the payload. Пусто — значит проверять нечего и лишний запрос к площадям не нужен;
// на сегодняшней базе, где помеченных деталей нет, пусто будет всегда.
//
// ПЕРЕХОД СЧИТАЕТСЯ ПО ЭФФЕКТИВНОМУ ЗНАЧЕНИЮ, А НЕ ПО ПРИСЛАННОМУ. Если поля на проводе не было
// (UngradedOmitted), запись сохраняет хранимое (IF(:ungraded_omitted, …)) — эффективное значение
// равно старому, перехода нет по определению, и молчащая вкладка не может ни включить флаг, ни
// нарваться на этот отказ. Деталь, уже помеченную в базе, тоже пропускаем: это НЕ переход, а если
// противоречие там уже лежит, то отказ на любом сохранении сделал бы такую карточку неспасаемой.
//
// Деталь без line_key — новая, ключ ей выпишет сам upsert, и площадей под ним быть не может.
func ungradedFlipKeys(pieces []entity.TechCardPiece, storedUngraded map[string]bool) map[string]int {
	out := map[string]int{}
	for i := range pieces {
		p := &pieces[i]
		key := strings.TrimSpace(p.LineKey)
		if key == "" || p.UngradedOmitted || !p.Ungraded || storedUngraded[key] {
			continue
		}
		out[strings.ToUpper(key)] = i
	}
	return out
}

// ungradedFlipOnSizedAreas refuses the save when a piece turning UNI on already carries per-size
// areas, and returns nil otherwise. Отказ той же природы и того же вида, что и
// ungraded_piece_measured_by_size на записи площадей: та же беда, увиденная с другого конца.
//
// Названы ВСЕ виновники сразу, а поле указывает на первого: чинить их всё равно одним заходом на
// вкладке выкроек, и отказ, выдающий их по одному, отправил бы человека мерить пять раз подряд.
func ungradedFlipOnSizedAreas(pieces []entity.TechCardPiece, flips map[string]int, sizedAreas map[string]bool) *entity.ValidationError {
	offenders := make([]int, 0, len(flips))
	for key, idx := range flips {
		if sizedAreas[key] {
			offenders = append(offenders, idx)
		}
	}
	if len(offenders) == 0 {
		return nil
	}
	sort.Ints(offenders)
	names := make([]string, 0, len(offenders))
	for _, i := range offenders {
		name := strings.TrimSpace(pieces[i].Name)
		if name == "" {
			name = strings.TrimSpace(pieces[i].LineKey)
		}
		names = append(names, "“"+name+"”")
	}
	return entity.NewFieldViolation(
		fmt.Sprintf("pieces[%d].ungraded", offenders[0]),
		"ungraded_piece_has_sized_areas",
		strings.Join(names, ", "),
		"re-measure the areas first: the piece holds per-size measurements, while an ungraded piece has "+
			"only one — sizeless. recompute the areas of this fabric on the patterns tab (or clear the "+
			"UNI mark); the server doesn't erase measured geometry by itself")
}

// sameMeasurement reports whether a submitted set is byte-for-byte what is already stored, under the
// same source fingerprint. Compared field by field rather than by a digest so that adding a column
// later cannot silently make two different measurements look equal.
func sameMeasurement(stored []entity.PieceAreaRow, submitted []entity.PieceAreaInput, fingerprint string) bool {
	if len(stored) != len(submitted) {
		return false
	}
	type key struct {
		piece string
		size  int64
	}
	have := make(map[key]entity.PieceAreaRow, len(stored))
	for _, r := range stored {
		if r.SheetFingerprint != fingerprint {
			return false
		}
		have[key{strings.ToUpper(strings.TrimSpace(r.PieceLineKey)), r.SizeId.Int64}] = r
	}
	for _, s := range submitted {
		r, ok := have[key{strings.ToUpper(strings.TrimSpace(s.PieceLineKey)), s.SizeId.Int64}]
		if !ok ||
			!r.AreaCm2.Equal(s.AreaCm2) ||
			// ПЕРИМЕТР УЧАСТВУЕТ В СРАВНЕНИИ НЕСИММЕТРИЧНО, и обе половины этой несимметричности
			// куплены дорого.
			//
			// ПОЯВЛЕНИЕ периметра — ИЗМЕНЕНИЕ. Обновлённый клиент присылает ту же геометрию,
			// ДОПОЛНЕННУЮ периметром (0305); признай мы это «тем же замером», периметр не появился
			// бы НИКОГДА — каждая следующая попытка сравнивалась бы ровно так же, — и краевое
			// дублирование молча отказывало бы на карточке, где оператор нажал «пересчитать» и
			// увидел, что всё сошлось.
			//
			// ИСЧЕЗНОВЕНИЕ периметра — НЕ ИЗМЕНЕНИЕ. Старая вкладка поля не знает и не шлёт его
			// вовсе; будь это изменением, её публикация того же самого замера прошла бы как правка и
			// full-replace записал бы NULL поверх уже снятых периметров — то есть СТАРЫЙ КЛИЕНТ
			// ГАСИЛ БЫ работу нового, молча и на всей карточке. Это тот же контракт «молчание ≠
			// стирание», что у cut_symmetry и ungraded на детали, только выраженный сравнением, а не
			// флагом: у строки замера флагу присутствия негде жить.
			!perimeterAgrees(r.PerimeterCm, s.PerimeterCm) ||
			r.ContourLayer != s.ContourLayer ||
			!r.SeamAllowanceMm.Equal(s.SeamAllowanceMm) ||
			r.Hulled != s.Hulled ||
			r.AmbiguousPick != s.AmbiguousPick {
			return false
		}
	}
	return true
}

// perimeterAgrees reports whether a submitted perimeter leaves the stored one alone.
//
// Асимметрия намеренная и объяснена на месте вызова: ОТСУТСТВИЕ присланного периметра — это «клиент
// не знает поля», а не «периметра нет». Единственный способ стереть уже снятый периметр — прислать
// замер, у которого его действительно нет по существу, а такого пути нет: клиент, умеющий считать
// периметр, считает его для каждой строки, которую вообще публикует.
func perimeterAgrees(stored, submitted decimal.NullDecimal) bool {
	if !submitted.Valid {
		return true
	}
	return stored.Valid && stored.Decimal.Equal(submitted.Decimal)
}

// pieceSetDiff returns "" when the submitted pieces are exactly the scope's expected set, and a
// readable description otherwise.
func pieceSetDiff(expected, submitted map[string]bool) string {
	var missing, extra []string
	for k := range expected {
		if !submitted[k] {
			missing = append(missing, k)
		}
	}
	for k := range submitted {
		if !expected[k] {
			extra = append(extra, k)
		}
	}
	if len(missing) == 0 && len(extra) == 0 {
		return ""
	}
	sort.Strings(missing)
	sort.Strings(extra)
	var parts []string
	if len(missing) > 0 {
		parts = append(parts, "not measured: "+strings.Join(missing, ", "))
	}
	if len(extra) > 0 {
		parts = append(parts, "not in this fabric scope: "+strings.Join(extra, ", "))
	}
	return strings.Join(parts, "; ")
}

// SaveTechCardPieceAreas replaces ONE fabric scope's measured areas.
//
// In a transaction because the sheet set it fingerprints and the rows it writes must be ONE
// snapshot: reading the sheets, then having somebody replace one, then writing a fingerprint of the
// OLD set would produce areas claiming to be current for files nobody measured — the forgery the
// fingerprint exists to prevent, reached by accident rather than malice.
func (s *Store) SaveTechCardPieceAreas(ctx context.Context, in entity.PieceAreaWrite) (entity.PieceAreaResult, error) {
	var out entity.PieceAreaResult
	requested := strings.TrimSpace(in.ScopeKey)
	if requested == "" {
		return out, entity.NewFieldViolation("scope_key", "required", "",
			"name the fabric scope: its purpose, or the BOM line's line_key when the card has not been sorted")
	}
	if len(in.Rows) == 0 {
		// An empty set is NOT «this fabric needs no pieces» — it is a parse that found nothing, and
		// storing it would turn a failed read into a confident zero area, i.e. a free garment.
		return out, entity.NewFieldViolation("areas", "empty", requested,
			"the parse produced no areas for this fabric — nothing is stored; check the contour layer and the block↔piece links")
	}
	err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		db := rep.DB()
		// ЗАМОК НА СТРОКЕ КАРТОЧКИ — ПЕРВЫМ ДЕЙСТВИЕМ, ДО ЛЮБОГО ЧТЕНИЯ.
		//
		// Замер и сохранение карточки правят РАЗНЫЕ таблицы, но проверяют друг друга: здесь читается
		// пометка UNI детали, а там (upsertTechCardPieces) — эти самые площади. Два обычных
		// snapshot-чтения такую пару не сериализуют: замер, прошедший проверку при флаге false и ещё
		// не закоммиченный, невидим для сохранения карточки, которое в этот момент ставит UNI, — и
		// коммитятся ОБЕ транзакции. Противоречие ложится в базу молча, а дальше его не поймает уже
		// ничто: для всех следующих сохранений флаг «уже true», то есть не переход.
		//
		// Строка tech_card — единственное, что у обоих путей общее, поэтому она и берётся замком.
		// Сохранение карточки держит на ней X-замок со своего `UPDATE tech_card SET lock_version =
		// lock_version + 1 … WHERE lock_version = :expected`, и он стоит ДО записи детей. Отсюда обе
		// возможные очереди:
		//   * карточка успела первой — этот SELECT ждёт её коммита, снимок открывается уже после
		//     него, пометка видна, и замер отвергает сам себя (ungraded_piece_measured_by_size);
		//   * замер успел первым — его бамп версии в конце сдвигает lock_version, оптимистичная
		//     проверка карточки не находит своей версии и отдаёт конфликт, а не тихую запись.
		// Повтор того же замера уходит в no-op и версию не двигает — но он и не добавляет ни одной
		// строки, так что противоречить новой пометке нечему.
		//
		// FOR UPDATE, А НЕ РАННИЙ БАМП ВЕРСИИ: бамп на входе 409-ил бы чужую открытую форму на каждом
		// «пересчитать», даже когда замер не изменился, — ровно то поведение, которое ниже
		// сознательно оставлено no-op'ом. Замок даёт сериализацию, ничего не меняя в строке.
		//
		// СТОИТ ДАЖЕ РАНЬШЕ ПРОВЕРКИ РЕЛИЗА, потому что в REPEATABLE READ снимок транзакции
		// открывается ПЕРВЫМ обычным чтением: любое чтение до замка зафиксировало бы состояние «до»,
		// и проверка заморозки судила бы по нему же.
		if err := lockTechCardRow(ctx, db, in.TechCardId); err != nil {
			return err
		}
		// РЕЛИЗ ЗАМОРАЖИВАЕТ СОДЕРЖИМОЕ, А ПЛОЩАДИ — СОДЕРЖИМОЕ. С тех пор как они уезжают в
		// слепок релиза (dto.ConvertEntityTechCardToPb), запись поверх released-карточки развела бы
		// живую карточку со слепком, по которому уже режут, и сделала бы состав слепка зависящим от
		// того, кто закоммитился первым. Проверка стоит ПЕРВОЙ и внутри той же транзакции — иначе
		// релиз, случившийся между проверкой и вставкой, всё равно бы её обошёл.
		if err := storeutil.RequireMutableTechCard(ctx, db, in.TechCardId); err != nil {
			return err
		}
		// ОДИН НАБОР СТРОК ТКАНИ НА ВСЮ ТРАНЗАКЦИЮ. Листы и связи блоков разрешаются в ОДНУ И ТУ ЖЕ
		// личность ткани (entity.FabricScopeIdentity), и если бы каждая половина читала BOM сама,
		// правка назначения между двумя чтениями развела бы их по разным ключам внутри одной проверки.
		lines, err := loadRollGoodsLines(ctx, db, in.TechCardId)
		if err != nil {
			return err
		}
		// An older client publishes the sheet's RAW binding: the line key of a line that has since been
		// sorted into a purpose. That key still names exactly one cloth, so the measurement is written
		// under the line's effective scope rather than refused; a key that names no cloth is refused.
		scopeKey, live := entity.LiveFabricScopeKey(requested, lines)
		if !live {
			return entity.NewFieldViolation("scope_key", "scope_not_live", requested,
				"choose a fabric purpose or unsorted/interlining BOM line that is still a live scope on this card")
		}
		sheetsByScope, err := scopeSheetRefs(ctx, db, in.TechCardId, lines)
		if err != nil {
			return err
		}
		mine := sheetsByScope[scopeKey]
		if len(mine) == 0 {
			return entity.NewFieldViolation("scope_key", "scope_has_no_sheets", scopeKey,
				"this fabric scope carries no pattern sheets on the server — upload them, or check that the scope key matches the card's purpose / line_key")
		}
		if diff := sheetSetDiff(mine, in.SheetLineKeys); diff != "" {
			return entity.NewFieldViolation("sheet_line_keys", "sheet_set_mismatch", diff,
				"re-run the measurement — the scope's sheets changed between the parse and this call, and areas built over a different set of files would answer for files nobody read")
		}
		// КОМПЛЕКТ ОБЯЗАН БЫТЬ ПОЛНЫМ, И ЭТО ПРОВЕРЯЕМОЕ УТВЕРЖДЕНИЕ, А НЕ ОБЕЩАНИЕ В КОММЕНТАРИИ.
		//
		// Ожидаемый состав скоупа — детали, у которых В ЭТОМ СКОУПЕ есть привязка блока чертежа
		// (tech_card_piece_dxf_block, 0262/0267). Именно из этих блоков клиент и меряет площадь, так
		// что любое расхождение означает ровно одно: измеряли не то, что карточка называет своим.
		//
		// Проверка нужна В ОБЕ СТОРОНЫ. Лишняя деталь — это чужой скоуп (у детали подкладки свой
		// контур и своя площадь, T4), и принять её значило бы приписать основной ткани площадь
		// подкладочной. Недостающая — это неполный комплект, а неполный комплект занижает площадь
		// изделия, заниженная площадь занижает норму, и обнаруживается это на складе, когда ткань
		// кончилась, а не на экране, где число придумали.
		//
		// СОСТАВ БЕРЁТСЯ ИЗ ТОГО ЖЕ scopeBlockRefs, ЧТО И ОТПЕЧАТОК НИЖЕ, а не отдельным запросом с
		// `scope_key = :scope`. Тот запрос сравнивал ВЕДРО записи с ЛИЧНОСТЬЮ ткани и на разобранной
		// карточке не находил ничего — «блоки не привязаны» при девяти привязанных блоках. Заодно
		// исчезает третье место, где скоуп разрешался бы в SQL: правило целиком осталось в Go.
		blocks, err := scopeBlockRefs(ctx, db, in.TechCardId, lines)
		if err != nil {
			return err
		}
		expected := make(map[string]bool, len(blocks[scopeKey]))
		for _, a := range blocks[scopeKey] {
			if k := strings.ToUpper(strings.TrimSpace(a.PieceLineKey)); k != "" {
				expected[k] = true
			}
		}
		if len(expected) == 0 {
			// Без привязок блоков полноту доказать НЕЧЕМ, и «примем что дали» здесь — это молчаливое
			// согласие на любой недобор.
			//
			// ТЕКСТ НАЗЫВАЕТ МЕСТО И ДЕЙСТВИЕ, А НЕ ЗАДАЧУ. Прежний («link the DXF blocks to the
			// pieces first») отправлял связывать блоки — и попадал в оператора, который их уже
			// связал: сопоставление живёт в форме карточки, пишется через setValue и до сохранения
			// карточки на сервер не приезжает вовсе. Человек смотрел в модалку, где связано всё, и
			// читал отказ как поломку. После починки скоупа (личность ткани вместо ведра записи,
			// см. scopeBlockRefs) это остаётся ЕДИНСТВЕННОЙ живой причиной пустоты здесь — значит
			// именно её и надо называть первой.
			return entity.NewFieldViolation("scope_key", "scope_has_no_block_links", scopeKey,
				"this fabric scope has no SAVED block→piece links, so a complete set cannot be proven. Open “↔ cut pieces” for this fabric on the PATTERNS tab, save the mapping, then save the card — a mapping that exists only in the form is invisible here")
		}
		// Детали карточки — для отдельной, более понятной жалобы на ключ, которого вообще нет.
		//
		// Имя и флаг UNI (0302) читаются здесь же, ОДНИМ запросом внутри той же транзакции: имя —
		// чтобы отказ называл деталь так, как её зовёт конструктор, а не двадцатью шестью символами
		// ULID; флаг — потому что «эта деталь одна на весь ряд» теперь хранимое заявление карточки, и
		// проверять замер против него надо тем же снимком, в котором проверялся состав комплекта.
		pieces, err := storeutil.QueryListNamed[struct {
			LineKey  string `db:"line_key"`
			Name     string `db:"name"`
			Ungraded bool   `db:"ungraded"`
		}](ctx, db, `SELECT COALESCE(line_key, '') AS line_key, name, ungraded FROM tech_card_piece WHERE tech_card_id = :id`,
			map[string]any{"id": in.TechCardId})
		if err != nil {
			return fmt.Errorf("load pieces of tech card %d: %w", in.TechCardId, err)
		}
		known := make(map[string]bool, len(pieces))
		ungradedNames := map[string]string{}
		for _, p := range pieces {
			if k := strings.ToUpper(strings.TrimSpace(p.LineKey)); k != "" {
				known[k] = true
				if p.Ungraded {
					ungradedNames[k] = strings.TrimSpace(p.Name)
				}
			}
		}
		sizeRows, err := storeutil.QueryListNamed[struct {
			SizeId int `db:"size_id"`
		}](ctx, db, `SELECT size_id FROM tech_card_size WHERE tech_card_id = :id`,
			map[string]any{"id": in.TechCardId})
		if err != nil {
			return fmt.Errorf("load size range of tech card %d: %w", in.TechCardId, err)
		}
		cardSizes := make(map[int]bool, len(sizeRows))
		cardSizeOrder := make([]int, 0, len(sizeRows))
		for _, sr := range sizeRows {
			if !cardSizes[sr.SizeId] {
				cardSizeOrder = append(cardSizeOrder, sr.SizeId)
			}
			cardSizes[sr.SizeId] = true
		}

		var unknown []string
		submitted := map[string]bool{}
		seen := map[string]bool{}
		// Какие размеры измерены у каждой детали — вход проверки полноты по паре (деталь, размер).
		sizesByPiece := map[string]map[int]bool{}
		for _, r := range in.Rows {
			k := strings.ToUpper(strings.TrimSpace(r.PieceLineKey))
			if k == "" || !known[k] {
				unknown = append(unknown, r.PieceLineKey)
				continue
			}
			submitted[k] = true
			// РАЗМЕР ОБЯЗАН БЫТЬ РАЗМЕРОМ ЭТОЙ КАРТОЧКИ. Площадь, записанная на размер вне ряда,
			// не попадёт ни в один расчёт (все они идут по ряду) и будет молча висеть, делая
			// комплект «полным» для читателя, считающего строки.
			//
			// ОТКАЗ НАЗЫВАЕТ РАЗМЕР, А НЕ ДЕТАЛЬ. Прежний клал в «конфликтующее» line_key детали —
			// то есть ULID, который оператору не говорит ничего, — и при этом умалчивал о размере,
			// единственном, что здесь виновато. А живая причина расхождения ровно одна и она не
			// про геометрию: ряд правлен в форме и не сохранён (модалка сопоставления деталей
			// заводит найденные в чертеже размеры в ряд карточки сама). Клиент это теперь ловит до
			// отправки, но человек, до которого отказ всё же дошёл, обязан прочесть, что делать.
			if r.SizeId.Valid && !cardSizes[int(r.SizeId.Int64)] {
				return entity.NewFieldViolation("areas", "size_not_in_range",
					fmt.Sprintf("size_id %d", r.SizeId.Int64),
					"this size is not in the card's SAVED size range — if it was just added in the form (the card's size range grows from the DXF on its own), save the card first, then measure")
			}
			if sizesByPiece[k] == nil {
				sizesByPiece[k] = map[int]bool{}
			}
			sizesByPiece[k][int(r.SizeId.Int64)] = true // 0 = ungraded
			// A duplicate (piece, size) in ONE payload is a client bug that the UNIQUE key would
			// report as a driver error with no field on it. Named here instead.
			dup := fmt.Sprintf("%s|%d", k, r.SizeId.Int64)
			if seen[dup] {
				return entity.NewFieldViolation("areas", "duplicate_piece_size", r.PieceLineKey,
					"one piece has two areas for the same size in this payload — measure once per (piece, size)")
			}
			seen[dup] = true
			if !r.AreaCm2.IsPositive() {
				return entity.NewFieldViolation("areas", "non_positive_area", r.PieceLineKey,
					"a piece with zero or negative area is a failed measurement, not a small piece")
			}
		}
		if len(unknown) > 0 {
			sort.Strings(unknown)
			return entity.NewFieldViolation("areas", "unknown_piece", strings.Join(unknown, ", "),
				"these line keys are not pieces of this card — re-read the card before measuring")
		}
		if diff := pieceSetDiff(expected, submitted); diff != "" {
			return entity.NewFieldViolation("areas", "piece_set_mismatch", diff,
				"measure the WHOLE scope: a missing piece understates the garment's area (and the norm derived from it), an extra one belongs to another fabric")
		}
		// ПОЛНОТА ПРОВЕРЯЕТСЯ ПО ПАРЕ (ДЕТАЛЬ, РАЗМЕР), А НЕ ПО ДЕТАЛИ.
		//
		// Проверка только по деталям пропускает ровно ту же беду, от которой защищает проверка по
		// деталям, просто на другой оси: набор, где деталь измерена на S и не измерена на L,
		// проходит целиком, и площадь изделия размера L молча теряет эту деталь. Норма L выходит
		// заниженной, и обнаруживается это там же, где всегда, — когда ткань кончилась.
		//
		// Деталь либо НЕ ГРАДУИРУЕТСЯ (ровно одна строка с пустым размером — она входит в каждый
		// размер целиком), либо градуируется и обязана иметь строку на КАЖДЫЙ размер ряда. Смесь
		// этих двух форм у одной детали — не «частичный ответ», а два разных утверждения о ней.
		//
		// ЗАЯВЛЕННАЯ БЕЗРАЗМЕРНОСТЬ ПРОВЕРЯЕТСЯ ПЕРВОЙ, потому что она объясняет причину точнее.
		// Помеченная UNI деталь, присланная по размерам, провалила бы и проверку ниже — но та
		// сказала бы «не хватает размеров» и отправила бы оператора домеривать то, чего у детали
		// нет.
		if diff := ungradedPieceSizedDiff(sizesByPiece, ungradedNames); diff != "" {
			return entity.NewFieldViolation("areas", "ungraded_piece_measured_by_size", diff,
				"the piece is marked ungraded (UNI): its contour is one for the whole size range, so it has exactly one measurement row — with no size. either clear the UNI mark on the cut pieces tab, or measure this piece once")
		}
		if diff := sizeCoverageDiff(sizesByPiece, cardSizeOrder); diff != "" {
			return entity.NewFieldViolation("areas", "size_set_incomplete", diff,
				"measure every size of the card's range for each piece (or exactly once with no size when the piece does not grade)")
		}

		fingerprint := entity.PieceAreaSourceFingerprint(mine, blocks[scopeKey])

		// ПОВТОР ТОГО ЖЕ ЗАМЕРА — НИЧЕГО НЕ ДЕЛАЕТ. Без этой проверки каждое нажатие «пересчитать»
		// на неизменившейся карточке двигало бы id и parsed_at, то есть переписывало бы провенанс
		// («измерено сегодня») там, где ничего не измеряли заново.
		existing, err := storeutil.QueryListNamed[entity.PieceAreaRow](ctx, db, `
			SELECT piece_line_key, size_id, area_cm2, perimeter_cm, contour_layer, seam_allowance_mm,
			       hulled, ambiguous_pick, sheet_fingerprint
			FROM tech_card_piece_area
			WHERE tech_card_id = :card AND scope_key = :scope
			ORDER BY piece_line_key, size_key`,
			map[string]any{"card": in.TechCardId, "scope": scopeKey})
		if err != nil {
			return fmt.Errorf("load stored piece areas of scope %q: %w", scopeKey, err)
		}
		if sameMeasurement(existing, in.Rows, fingerprint) {
			out = entity.PieceAreaResult{ScopeKey: scopeKey, SheetFingerprint: fingerprint, Stored: len(existing)}
			return nil
		}

		// FULL REPLACE OF THIS SCOPE ONLY. A piece that left the fabric must lose its area here, or
		// the garment keeps paying for cloth it no longer cuts.
		if err := storeutil.ExecNamed(ctx, db, `
			DELETE FROM tech_card_piece_area WHERE tech_card_id = :card AND scope_key = :scope`,
			map[string]any{"card": in.TechCardId, "scope": scopeKey}); err != nil {
			return fmt.Errorf("clear piece areas of scope %q: %w", scopeKey, err)
		}
		for _, r := range in.Rows {
			if err := storeutil.ExecNamed(ctx, db, `
				INSERT INTO tech_card_piece_area
					(tech_card_id, scope_key, piece_line_key, size_id, area_cm2, perimeter_cm,
					 contour_layer, seam_allowance_mm, hulled, ambiguous_pick,
					 sheet_fingerprint, parsed_by)
				VALUES (:card, :scope, :piece, :size, :area, :perimeter,
				        :layer, :seam, :hulled, :ambiguous,
				        :fp, :by)`,
				map[string]any{
					"card":      in.TechCardId,
					"scope":     scopeKey,
					"piece":     strings.ToUpper(strings.TrimSpace(r.PieceLineKey)),
					"size":      r.SizeId,
					"area":      r.AreaCm2,
					"perimeter": r.PerimeterCm,
					"layer":     r.ContourLayer,
					"seam":      r.SeamAllowanceMm,
					"hulled":    r.Hulled,
					"ambiguous": r.AmbiguousPick,
					"fp":        fingerprint,
					"by":        in.ParsedBy,
				}); err != nil {
				return fmt.Errorf("write piece area %q: %w", r.PieceLineKey, err)
			}
		}
		// ЗАМЕР — МУТАЦИЯ АГРЕГАТА СТИЛЯ, ПОТОМУ ЧТО С Ф-П ОН ВХОДИТ В ПОДПИСЬ КОСТИНГ.
		//
		// Без этого бампа возможна такая последовательность: путь сохранения карточки читает токен
		// входов себестоимости, кто-то в этот момент перемеряет площади, карточка коммитит подпись
		// со СТАРЫМ токеном — и подпись рождается устаревшей, а оптимистический замок карточки этого
		// не замечает, потому что версия не двигалась. Рецепт колорвея бампает по той же причине.
		//
		// Бампается ТОЛЬКО при реальном изменении: повтор того же замера выше уходит в no-op и версию
		// не двигает, иначе «пересчитать» на неизменившейся карточке 409-ил бы чужую открытую форму
		// ни за что.
		if err := storeutil.ExecNamed(ctx, db,
			`UPDATE tech_card SET lock_version = lock_version + 1 WHERE id = :id`,
			map[string]any{"id": in.TechCardId}); err != nil {
			return fmt.Errorf("bump lock for piece areas: %w", err)
		}
		out = entity.PieceAreaResult{
			ScopeKey:         scopeKey,
			SheetFingerprint: fingerprint,
			Stored:           len(in.Rows),
		}
		return nil
	})
	if err != nil {
		return entity.PieceAreaResult{}, err
	}
	return out, nil
}
