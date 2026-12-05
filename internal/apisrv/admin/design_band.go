package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"time"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/bucket"
	"github.com/jekabolt/grbpwr-manager/internal/dto"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store/design"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	pb_common "github.com/jekabolt/grbpwr-manager/proto/gen/common"
	"github.com/shopspring/decimal"
	"golang.org/x/image/webp"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	pb_decimal "google.golang.org/genproto/googleapis/type/decimal"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ─────────────────────────── refusals ───────────────────────────

// designErrorDomain is the domain of every ErrorInfo this file attaches. One domain, one place to
// look, and a client can branch on Reason without matching English prose.
const designErrorDomain = "design.grbpwr.com"

// designRefusals is THE table. Every refusal of 10 §3 appears exactly once, with its gRPC code and
// the machine token the client branches on.
//
// WHY A TABLE AND NOT A SWITCH PER HANDLER. The taxonomy is a contract: a code the client has
// never heard of is a code it cannot undo, and the one way that happens is a second, divergent
// mapping growing next to the first. In particular the residual 1062 of the lazy slot birth is
// mapped INTO slot_rev_mismatch by the store, so it can never reach a client as Internal.
var designRefusals = []struct {
	err    error
	code   codes.Code
	reason string
}{
	{entity.ErrDesignSlotRevMismatch, codes.Aborted, "slot_rev_mismatch"},
	{entity.ErrDesignLayerRevMismatch, codes.Aborted, "layer_rev_mismatch"},
	// colour_plan_rev_mismatch — тот же класс, что два соседа выше, и ОТДЕЛЬНЫЙ ТОКЕН намеренно:
	// у клиента здесь другой экран и другое объяснение («коллега сохранил свой план цвета, ваш
	// не записан»), а различить их он может только по машинному слову.
	{entity.ErrDesignColourPlanRevMismatch, codes.Aborted, "colour_plan_rev_mismatch"},
	// joins_rev_mismatch — the flat route's join list (0397): a regeneration or another tab saved first.
	{entity.ErrDesignJoinsRevMismatch, codes.Aborted, "joins_rev_mismatch"},
	// parts_pieces_rev_mismatch — PARTS' pieces list (M6): another tab saved the list first.
	{entity.ErrDesignPartsPiecesRevMismatch, codes.Aborted, "parts_pieces_rev_mismatch"},
	{entity.ErrDesignForeignCardPlate, codes.FailedPrecondition, "foreign_card_plate"},
	{entity.ErrDesignCompositePlate, codes.FailedPrecondition, "composite_plate"},
	{entity.ErrDesignHiddenPlate, codes.FailedPrecondition, "hidden_plate"},
	// ТОЛЬКО ДЛЯ ПОКАЗА (0361, D-24) — один токен на три двери стора (слот, роль референса, разрез
	// «для промпта»); денежная дверь прогона отказывает своим `display_only_input`, потому что там
	// нужно назвать ещё и ИСТОЧНИК входа.
	{entity.ErrDesignDisplayOnly, codes.FailedPrecondition, "display_only"},
	{entity.ErrDesignWrongKind, codes.FailedPrecondition, "wrong_kind"},
	{entity.ErrDesignPictureAlreadyInSlot, codes.FailedPrecondition, "picture_already_in_slot"},
	{entity.ErrDesignDetailNameRequired, codes.FailedPrecondition, "detail_name_required"},
	{entity.ErrDesignSlotFilled, codes.FailedPrecondition, "slot_filled"},
	{entity.ErrDesignNotADetailSlot, codes.FailedPrecondition, "not_a_detail_slot"},
	// SetDesignDetailKept (0400): the views moved under the person is a race (Aborted, re-read the band).
	{entity.ErrDesignNotAFlatDetail, codes.FailedPrecondition, "not_a_flat_detail"},
	{entity.ErrDesignDetailEmpty, codes.FailedPrecondition, "detail_empty"},
	// nothing_to_hold — «remove from prompt» on a picture that is not in the prompt (109 §5).
	{entity.ErrDesignNothingToHold, codes.FailedPrecondition, "nothing_to_hold"},
	{entity.ErrDesignDetailNotStale, codes.FailedPrecondition, "detail_not_stale"},
	{entity.ErrDesignViewsChanged, codes.Aborted, "views_changed"},
	{entity.ErrDesignInSlot, codes.FailedPrecondition, "in_slot"},
	{entity.ErrDesignLiveRunInput, codes.FailedPrecondition, "live_run_input"},
	{entity.ErrDesignLiveCropParent, codes.FailedPrecondition, "live_crop_parent"},
	{entity.ErrDesignNotComposite, codes.FailedPrecondition, "not_composite"},
	{entity.ErrDesignEmptyLayer, codes.FailedPrecondition, "empty_layer"},
	{entity.ErrDesignForeignMedia, codes.FailedPrecondition, "foreign_media"},
	{entity.ErrDesignStrokesTooLarge, codes.InvalidArgument, "strokes_too_large"},
	// InvalidArgument, NOT NotFound. «Unknown ghost_view» answered with NotFound would send a
	// person to reload a band that is perfectly present, instead of fixing the request.
	{entity.ErrDesignInvalidArgument, codes.InvalidArgument, "invalid_argument"},
	{entity.ErrDesignNotFound, codes.NotFound, "not_found"},
	{entity.ErrDesignNotImplemented, codes.Unimplemented, "not_implemented"},
	// ─── ОЧЕРЕДЬ И ДЕНЬГИ ───
	//
	// ЭТИХ ТРЁХ ЗДЕСЬ НЕ БЫЛО, И ЦЕНА ПРОПУСКА НАЗЫВАЕТСЯ ТОЧНО: всё, чего нет в таблице, уходит
	// на провод как Internal «failed to …» ПЛЮС строка ERROR в логе. То есть ОЖИДАЕМЫЙ ОТКАЗ
	// выглядел поломкой сервера — человек упирался в дневной потолок и получал «что-то сломалось»,
	// а дежурный получал ошибку в логе на штатное состояние дня.
	//
	// ⚠ ЗДЕСЬ БЫЛ budget_exceeded, И ЕГО НЕТ (0358, L-8). Отказ по деньгам снят вместе с самим
	// потолком, поэтому токен НЕДОСТИЖИМ — а недостижимая ветка на проводе хуже отсутствующей:
	// клиент продолжал бы рисовать «потолок исчерпан», состояние, которого сервер больше не
	// производит. Ветку в клиенте надо снять отдельным изменением (координатор маршрутизирует).
	// claim_lost — Aborted, В ОДНОМ РЯДУ С slot_rev_mismatch И bench_moved, потому что это тот же
	// самый класс: оптимистичный захват не подтвердился, состояние уехало, и правильное действие —
	// ПЕРЕЧИТАТЬ И ПОВТОРИТЬ. Internal сказал бы «сломались мы», и клиент, который умеет
	// откатывать Aborted, откатывать бы не стал.
	{entity.ErrDesignClaimLost, codes.Aborted, "claim_lost"},
	// run_terminal — FailedPrecondition: прогон УЖЕ КОНЧИЛСЯ, и повтор его не двигает. Отдельно от
	// claim_lost намеренно — «ты опоздал» и «строка закончена» разные новости, и повторять
	// вторую бессмысленно, в отличие от первой.
	{entity.ErrDesignRunTerminal, codes.FailedPrecondition, "run_terminal"},
	// ─── ПОЛКИ АССЕТОВ (0354) ───
	//
	// Четыре отказа, и КАЖДЫЙ из них называет своё, потому что действие человека у всех четырёх
	// разное: выбрать полку, вписать имя, убрать лишнее с полки, снять раппорт с не-паттерна.
	// Схлопнуть их в общий invalid_argument значило бы отдать клиенту один экран «запрос не
	// годится» на четыре разные починки.
	//
	// ДВА ПЕРВЫХ — InvalidArgument: запрос ЧИНИБЕЛЕН правкой того же запроса. Два последних —
	// FailedPrecondition: запрос правильный, не годится СОСТОЯНИЕ (полка полна; полка не та,
	// на которой раппорт имеет смысл), и чинится оно другим жестом, а не редактированием поля.
	{entity.ErrDesignAssetKindUnknown, codes.InvalidArgument, "asset_kind_unknown"},
	{entity.ErrDesignAssetNameRequired, codes.InvalidArgument, "asset_name_required"},
	{entity.ErrDesignAssetTooMany, codes.FailedPrecondition, "asset_too_many"},
	{entity.ErrDesignAssetNotAPattern, codes.FailedPrecondition, "asset_not_a_pattern"},
	// ─── ОСЬ КОЛОРВЕЯ (0356, L-2/L-3) ───
	//
	// colorway_forbidden — InvalidArgument: запрос чинится правкой самого запроса (колорвей назван
	// там, где оси нет по существу — у флэта). Два других — FailedPrecondition, тот же класс, что
	// foreign_card_plate и wrong_kind: запрос правильной формы, не годится СОСТОЯНИЕ.
	{entity.ErrDesignColorwayForbidden, codes.InvalidArgument, "colorway_forbidden"},
	{entity.ErrDesignForeignColorway, codes.FailedPrecondition, "foreign_colorway"},
	{entity.ErrDesignColorwayMismatch, codes.FailedPrecondition, "colorway_mismatch"},
	// foreign_bom_line (0368) — сосед foreign_colorway и того же класса: строка BOM, названная
	// слотом пары, не этой карточки. FailedPrecondition на КАЖДОЙ двери — и у SetDesignAssetBinding,
	// и у денежной двери прогона паттерна, — одним токеном.
	{entity.ErrDesignForeignBomLine, codes.FailedPrecondition, entity.DesignErrorCodeForeignBomLine},
	// Род ассета против семьи строки BOM (fabrics and hardware bench): тот же класс и те же токены,
	// что у денежной двери прогона паттерна.
	{entity.ErrDesignHardwareOnClothLine, codes.FailedPrecondition, entity.DesignErrorCodeHardwareOnClothLine},
	{entity.ErrDesignClothOnTrimLine, codes.FailedPrecondition, entity.DesignErrorCodeClothOnTrimLine},
	// ambiguous_flatten_base — FailedPrecondition того же класса: запрос правилен, не годится
	// СОСТОЯНИЕ (один файл зарегистрирован на карточке под несколькими колорвеями, а слой не
	// назвал, поверх которого из них рисовали).
	{entity.ErrDesignAmbiguousFlattenBase, codes.FailedPrecondition, "ambiguous_flatten_base"},
	// ─── «ПЕРЕЗАПИСАТЬ» ПРАВКОЙ (0369, O-53) ───
	//
	// replace_mismatch — InvalidArgument: запрос назвал не тот кадр (чужая карточка, не та подложка
	// слоя), и чинится он правкой запроса. Остальные — FailedPrecondition того же класса, что
	// live_crop_parent: запрос правильной формы, не годится СОСТОЯНИЕ — у кадра уже есть замена
	// (сюда приходит повтор перезаписи без ключа и разрез заменённого листа; метаданные несут
	// head_picture_id — см. designErrorFacts), медиа кадра стоит на техническом листе карточки
	// (technical_sheet, 27.09: тех-пакет напечатал бы две плиты одного вида), от листа отрезаны
	// куски, которые ещё стоят, либо кадр спрятан (hidden_picture). hidden_picture — ОДНА строка на
	// две двери: разрез спрятанного кадра (O-53 review, раунд 3: его куски родились бы живыми под
	// родителем, которого не видно) и перезапись спрятанного оригинала (27.09: правка встала бы
	// преемником кадра, убранного с экрана; починка — «save as new»). Слово одно, потому что и новость
	// одна — «кадр спрятан, этот жест над ним не делается», — а починку называет текст отказа.
	// hidden_picture — не hidden_plate: тот отказывает постановке в слот, и клиенту это другая новость
	// и другой экран.
	{entity.ErrDesignReplaceMismatch, codes.InvalidArgument, "replace_mismatch"},
	{entity.ErrDesignAlreadyReplaced, codes.FailedPrecondition, "already_replaced"},
	{entity.ErrDesignTechnicalSheet, codes.FailedPrecondition, "technical_sheet"},
	{entity.ErrDesignCutSheet, codes.FailedPrecondition, "cut_sheet"},
	{entity.ErrDesignHiddenPicture, codes.FailedPrecondition, "hidden_picture"},
	// ─── UNDO / REDO ПРАВКИ (0387, T28 v2) ───
	//
	// stale_chain — FailedPrecondition, как и велит контракт: CAS по текущей версии цепочки не сошёлся,
	// клиент перечитывает полосу. undone_picture — жест над отменённым звеном (перезапись, разрез,
	// постановка в слот); чинится redo либо «save as new».
	{entity.ErrDesignStaleChain, codes.FailedPrecondition, "stale_chain"},
	{entity.ErrDesignNothingToUndo, codes.FailedPrecondition, "nothing_to_undo"},
	{entity.ErrDesignNothingToRedo, codes.FailedPrecondition, "nothing_to_redo"},
	{entity.ErrDesignUndonePicture, codes.FailedPrecondition, "undone_picture"},
	// ─── УДАЛИТЬ НАСОВСЕМ (O-68, D-74) ───
	//
	// picture_not_found — NotFound СВОИМ токеном, а не общим not_found: модалка удаления называет
	// картинку, и «её уже нет» — другой экран, чем «полосы нет». picture_is_root —
	// FailedPrecondition того же класса, что hidden_picture: запрос правилен, СОСТОЯНИЕ отказывает
	// (у картинки нет derived_from — плиту прогона и загрузку руками прячут, не стирают).
	{entity.ErrDesignPictureNotFound, codes.NotFound, "picture_not_found"},
	{entity.ErrDesignPictureIsRoot, codes.FailedPrecondition, "picture_is_root"},
}

// designError translates a store error into the status the client knows how to act on. metadata is
// optional extra the caller wants carried — the slot's current state, for instance.
//
// If the detail cannot be attached THE REFUSAL STILL GOES OUT, plain: a client that cannot read
// the reason falls back to what it always showed, while one that lost the refusal itself would be
// handed a broken screen.
func designError(ctx context.Context, op string, err error, metadata map[string]string) error {
	for _, r := range designRefusals {
		if errors.Is(err, r.err) {
			st := status.New(r.code, err.Error())
			md := map[string]string{"reason": r.reason}
			for k, v := range designErrorFacts(err) {
				md[k] = v
			}
			for k, v := range metadata {
				md[k] = v
			}
			withDetails, derr := st.WithDetails(&errdetails.ErrorInfo{
				Reason: r.reason, Domain: designErrorDomain, Metadata: md,
			})
			if derr != nil {
				return st.Err()
			}
			return withDetails.Err()
		}
	}
	slog.Default().ErrorContext(ctx, op, slog.String("err", err.Error()))
	return status.Errorf(codes.Internal, "%s", op)
}

// designErrorFacts — ТО, ЧТО ОТКАЗ НЕСЁТ САМ: поля типизированной ошибки стора, переложенные в
// метаданные ErrorInfo. Живёт в designError, а не у каждой двери, потому что дверь, забывшая
// переложить, отдала бы тот же отказ без ответа, — а already_replaced приходит в две двери
// (перезапись и разрез) и из двух мест (транзакция стора и предпроверка хендлера).
//
// head_picture_id — голова цепочки замен: кадр, который стоит на месте названного сейчас. Без неё
// «уже заменён» оставлял клиенту гадать, чья правка встала на место и не его ли это собственная,
// потерявшая ответ.
func designErrorFacts(err error) map[string]string {
	var replaced *entity.DesignReplacedError
	if errors.As(err, &replaced) {
		return map[string]string{"head_picture_id": strconv.Itoa(replaced.HeadPictureId)}
	}
	return nil
}

// designSlotDetails is what rides along with slot_rev_mismatch. THE PLATE IS IN IT, not only its
// id: the whole point of this refusal is to show the person what stands in the slot right now, and
// a bare id shows nothing.
func designSlotDetails(slot *entity.DesignBenchSlot) map[string]string {
	if slot == nil {
		return nil
	}
	md := map[string]string{
		"slot_id":  strconv.Itoa(slot.Id),
		"slot_rev": strconv.Itoa(slot.SlotRev),
		"view_key": slot.ViewKey,
		"set_by":   slot.SetBy,
		"picture_id": func() string {
			if slot.PictureId.Valid {
				return strconv.Itoa(int(slot.PictureId.Int32))
			}
			return "0"
		}(),
	}
	if slot.Picture != nil {
		md["picture_source_class"] = slot.Picture.SourceClass
		if slot.Picture.Media != nil {
			md["picture_thumbnail"] = slot.Picture.Media.ThumbnailMediaURL
		}
	}
	return md
}

// designActor is the username stamped on every write of the band. Without it a race between two
// authors is invisible on the row.
func designActor(ctx context.Context) string {
	return authsrv.GetAdminUsername(ctx)
}

// ─────────────────────────── reads ───────────────────────────

// GetDesignBand is ONE read of the whole band.
func (s *Server) GetDesignBand(ctx context.Context, req *pb_admin.GetDesignBandRequest) (*pb_admin.GetDesignBandResponse, error) {
	benchSel := entity.DesignColorwayRef(req.GetBenchColorwayId())
	if !benchSel.Valid() {
		return nil, status.Errorf(codes.InvalidArgument,
			"bench_colorway_id %d is neither a colourway id, 0 (the whole bench) nor %d (the colourway-less bench)",
			req.GetBenchColorwayId(), entity.DesignColorwayUnattributed)
	}
	band, err := s.repo.Design().GetBand(ctx, int(req.GetTechCardId()), design.DefaultRunPageLimit)
	if err != nil {
		return nil, designError(ctx, "failed to read the design band", err, nil)
	}
	// MOODBOARD LABELS (101): a lost task (pending past the stale window) or a board not looked at for
	// a while is re-synced in the background — the band read never waits for a model.
	s.designBoardLabelLazy(ctx, int(req.GetTechCardId()), band.References)
	// Картинки входов резолвятся ОДНИМ запросом на всю страницу прогонов — см. довод у
	// joinDesignRunInputMedia; снимок хранит только идентификаторы.
	runsPb := designRunsToPb(ctx, band.Runs)
	s.joinDesignRunInputMedia(ctx, runsPb)
	resp := &pb_admin.GetDesignBandResponse{
		Bench:         designBenchToPb(designBenchForColorway(band.Bench, benchSel)),
		Budget:        designBudgetToPb(band.Budget),
		References:    designReferencesToPb(band.References),
		Layers:        designLayersToPb(band.Layers, false),
		TotalRuns:     int32(band.TotalRuns),
		ArchivedRuns:  int32(band.ArchivedRuns),
		MaxRrev:       int32(band.MaxRrev),
		ColourRecipes: designColourRecipesToPb(ctx, band.ColourRecipes),
		HiddenByRun:   intMapToPb(band.HiddenByRun),
		HiddenByBatch: intMapToPb(band.HiddenByBatch),
		Runs:          runsPb,
		Batches:       designBatchesToPb(band.Batches),
		NextPageToken: design.EncodePageToken(band.NextCursor, band.NextBatchCursor, true),
		// W-13, ЗЕРКАЛО ДЛЯ ЭКРАНА. Сам гейт стоит в StartDesignRun и отказывает `threed` без
		// непрятанного рендера; этот флаг существует ровно затем, чтобы полоса рисовала дверь
		// закрытой, а не пускала человека в отказ. Считает его GetBand по ВСЕЙ карточке — клиент,
		// вычисляющий то же правило по выданной ему странице, ошибался бы ровно на те рендеры,
		// которые на страницу не попали, то есть на обычной карточке с историей.
		HasFabricRender: band.HasFabricRender,
		// ДВЕРЬ 3D РИСУЕТСЯ ПО ЗАНЯТОМУ ВЕРСТАКУ, А НЕ ПО СОСЕДНЕМУ ФЛАГУ (L-3, D5): гейт
		// StartDesignRun(threed) отказывает колорвею вне этого множества, и множество считается
		// по тем же занятым render-слотам, из которых прогон соберёт входы. 0 в списке =
		// неатрибутированный легаси-верстак, открывающий только безколорвейное 3D.
		RenderBenchColorwayIds: intsToInt32(band.RenderBenchColorways),
		// ПОЛКИ И ИХ РАЗМЕТКА ЕДУТ ЭТИМ ЖЕ ЧТЕНИЕМ (0354). Убери эти две строки — полоса
		// по-прежнему отвечает 200, стена полок просто пустеет, а метки на флэтах исчезают:
		// молчаливая потеря, которую ловит только проба формы ответа.
		Assets:          designAssetsToPb(band.Assets),
		AssetPlacements: designAssetPlacementsWithPicturesToPb(band.AssetPlacements, band.AssetPlacementPictures),
		// ТКАНИ ПАР (КОЛОРВЕЙ, СЛОТ), 0368 — ВСЯ КАРТОЧКА, bench_colorway_id ИХ НЕ СУЖАЕТ. Конвертер
		// отдаёт [] при пустоте, и это несущее: на проводе пустой список значит «ничего не выбрано»,
		// а отсутствие — «старый бинарь», против которого клиент не рисует двери слотов.
		AssetBindings: designAssetBindingsToPb(band.AssetBindings),
		// ВЫХОДЫ КАРТОЧКИ ЦЕЛИКОМ, А НЕ ВЫХОДЫ ЭТОЙ СТРАНИЦЫ (H-9). Раздел «рендеры этой
		// карточки» читал `Runs` — двенадцать свежих строк ленты — и терял рендеры по одному:
		// всякий прогон любого рода выталкивал из окна старый, а вместе с ним уходили и кропы,
		// нарезанные из его листа. Здесь область видимости совпадает с обещанием заголовка.
		//
		// СНИМАТЬ ЭТИ ТРИ СТРОКИ НЕЛЬЗЯ ПО ТОЙ ЖЕ ПРИЧИНЕ, ЧТО И ДВЕ СТРОКИ ПОЛОК ВЫШЕ: полоса
		// по-прежнему ответит 200, а раздел просто вернётся к постраничному чтению — молчаливая
		// потеря, которую ловит только проба формы ответа.
		//
		// OutputsTotalByColorway — ПОДПИСЬ УСЕЧЕНИЯ ТОМУ, КТО СУЖАЕТ. Потолок тратится поколорвейно,
		// поэтому карточный OutputsTotal не отвечает на вопрос раздела вовсе: «больше двухсот
		// где-то на карточке» не говорит, всё ли показано в колорвее F. Убери эту строку — раздел
		// снова не сможет отличить «это всё» от «это первые шестьдесят».
		Outputs:                designCardOutputsToPb(band.Outputs),
		OutputsTotal:           int32(band.OutputsTotal),
		OutputsTotalByColorway: intMapToPb(band.OutputsTotalByColorway),
		// OutputsTotalByWorkflow (band 31) — «newest 60 of N» on a PLAYGROUND tile: the true number of
		// outputs per run_workflow, counted by the store with the SAME expression that stamps
		// run_workflow and cuts the window (store/design designCardOutputsWorkflow). Drop this line and
		// the band still answers 200 while every tile captions «of 0».
		//
		// ⚠ ONLY SECTION-1 TILES HAVE A WINDOW OF THEIR OWN (G-02, Fable m-8 — accepted, 06 §23.6).
		// change_color, swap_fabrics and image_to_3d are counted here too, but their outputs are cut
		// by the COLOURWAY window of section 0 (window key '' — store/design
		// designCardOutputsWindowKey), which they share with each other. So «newest 60 of N» is true
		// only for the section-1 tiles; on those three tiles the listed rows can be fewer than 60
		// while N ≫ 60 — the client captions them «N in total», never «newest 60 of N».
		//
		// THE ACTIVE-RUN PIN NEEDS NOTHING HERE (Codex 9, checked 2026-09-27): the live placeholder is
		// the client's — playground/results.tsx `pinned` filters `runs` (this response's first
		// history page, design.DefaultRunPageLimit newest rows) by isRunLive. A run still working has
		// no outputs to list, so no output window can drop it. The one residual: a run older than
		// DefaultRunPageLimit newer runs of the same card leaves page 1 while still live — which takes
		// that many presses queued behind it on a one-run-at-a-time worker, all of them live and all of
		// them drawn. Accepted; a server union of active runs would have to be kept out of the
		// history cursor, and nothing on the band needs it today.
		OutputsTotalByWorkflow: intMapStringToPb(band.OutputsTotalByWorkflow),
		// ЦВЕТОВОЙ ПЛАН (0364). nil = у карточки плана нет — ответ, а не молчание: клиент рисует
		// дверь покраски по САМОМУ ПРИСУТСТВИЮ поля («этот сервер умеет план»), а его содержимое
		// читает как состояние. Убери эту строку — полоса по-прежнему ответит 200, строка деталей
		// просто опустеет, а клиент, отличающий «нет плана» от «сервер старый», решит, что сервер
		// откатили, и закроет дверь: молчаливая потеря, которую ловит только проба формы ответа.
		// ⚠ И КАРТИНКИ КАРТ ЕДУТ ЭТИМ ЖЕ ЧТЕНИЕМ — их соединяет сам конвертер (он метод именно
		// поэтому). PNG карты нигде больше в этом ответе не лежит: он не кадр, не плита и не полка,
		// поэтому без соединения план возвращался бы набором чисел, и сохранённая покраска
		// переживала бы перезагрузку только в базе.
		ColourPlan: s.designColourPlanToPb(ctx, band.ColourPlan),
		// ПРИЗНАК ВОЗМОЖНОСТИ, А НЕ СОСТОЯНИЕ КАРТОЧКИ (B7). Константа здесь — это и есть весь
		// смысл поля: «этот бинарь усыновляет неатрибутированную плиту верстаком, в который её
		// кладут». Клиент читает его ПРИСУТСТВИЕ (доктрина has_fabric_render/colour_plan: нет
		// поля — читай как «не сказано», то есть как старый бинарь) и рисует по нему дверь
		// «семпл → колорвей»: mark ▸ и apply splitted предлагают семпл-плите чужие столбцы только
		// тут. Определять то же самое по факту отказа нельзя — денег это не стоит, но человек
		// получает «попробуй и посмотри» вместо двери.
		//
		// Убери эту строку — полоса по-прежнему ответит 200, а перенос семпла в колорвей молча
		// исчезнет с экрана на сервере, который его умеет: ровно та молчаливая потеря, которую
		// ловит только проба формы ответа.
		BenchAdoptsUnattributed: true,
		// ПРИЗНАК ВОЗМОЖНОСТИ ПЛЕЙГРАУНДА, И ОН ЖЕ — ЕГО ЯЧЕЙКА НА РЕЛЬСЕ. Пустой список значит
		// «этот сервер плейграунда не умеет» (старый бинарь, выключенная генерация, не подключённый
		// маршрут), и клиент не рисует ячейку вовсе — вместо того, чтобы пускать человека в отказ.
		// Считается ОДНОЙ лестницей с дверью: см. designFreeformPresets.
		FreeformPresets: s.designFreeformPresets(),
		// PLAYGROUND phase 2 capabilities (fields 28–30): always present, [] when closed — the
		// client gates each phase-2 form on the field's presence [Codex 10].
		PlaygroundWorkflows: s.designPlaygroundWorkflows(),
		ImageModels:         s.designImageModels(),
		ThreedOptions:       s.designThreedOptions(),
		// PLAYGROUND phase 3 (field 32): the kinds the door accepts right now — always present, []
		// when generation is off; ABSENT only on an older binary.
		RunKinds: s.designRunKinds(),
		// PLAYGROUND phase 3 (field 33, B-15): the slug SuggestPrompts answers with; empty when the
		// Ideas door is closed (no OPENROUTER_API_KEY, or OPENROUTER_MODEL_IDEAS=off) — the client
		// then draws the static Ideas list only. Drop this line and the band still answers 200 while
		// every Ideas menu stays static on a server that can suggest.
		SuggestPromptsModel: s.designSuggestPromptsModel(),
		// AUTO PARTS (0390, field 34): the cached answers of the flat each side holds now.
		// M6: only the rows named under the pieces list's current rev.
		PartsSuggestions: designPartsSuggestionsToPb(designPartsCurrentRows(band.PartsSuggestions, band.PartsPieces)),
		// FLAT ROUTE (0397, field 35): the card's current join list; absent = none yet.
		Joins: designJoinsToPb(band.Joins),
		// The wall-clock cap (fields 36–37): the client draws elapsed / limit from started_at.
		ImageRunCapSeconds: int32(s.designRunCap().Seconds()),
		CappedRunKinds:     entity.DesignCappedRunKinds(),
		// PARTS · the pieces list (M6, field 38): the closed names the labeller uses; absent = none.
		PartsPieces: designPartsPiecesToPb(band.PartsPieces, band.FlatMedia),
	}
	// ⚠ ШТАМП ВЫХОДА НЕ НЕСЁТ ДЕНЕГ, И ПОТОМУ stripDesignCosting ЕГО НЕ КАСАЕТСЯ. Проверено по
	// полям, а не по названию: DesignCardOutput везёт id прогона, род, rrev и колорвей —
	// price_estimate/price_actual остались на DesignRun, а он редактируется здесь же строкой ниже.
	// Появится на выходе хоть одно денежное поле — эту строку придётся расширить, и молча она не
	// расширится сама.
	s.stripDesignCosting(ctx, resp.Runs, resp.Budget)
	return resp, nil
}

// ListDesignRuns is one page of the history, with the upload shelves of the same page.
func (s *Server) ListDesignRuns(ctx context.Context, req *pb_admin.ListDesignRunsRequest) (*pb_admin.ListDesignRunsResponse, error) {
	if req.GetLimit() > design.MaxRunPageLimit {
		return nil, status.Errorf(codes.InvalidArgument,
			"limit %d is above the ceiling of %d", req.GetLimit(), design.MaxRunPageLimit)
	}
	runCursor, batchCursor, tokenArchived, ok := design.DecodePageToken(req.GetPageToken())
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "page_token is not a cursor of this list")
	}
	includeArchived := req.GetIncludeArchived()
	if req.GetPageToken() != "" {
		// THE TOKEN WINS. Its cursor was taken over a particular row set, and continuing it under
		// a different filter is what silently skips rows halfway through a pagination. Starting a
		// new listing (empty token) is where the request's own flag decides.
		includeArchived = tokenArchived
	}
	page, err := s.repo.Design().ListRuns(ctx, entity.DesignRunPage{
		TechCardId:      int(req.GetTechCardId()),
		Limit:           int(req.GetLimit()),
		Cursor:          runCursor,
		BatchCursor:     batchCursor,
		IncludeArchived: includeArchived,
	})
	if err != nil {
		return nil, designError(ctx, "failed to list design runs", err, nil)
	}
	runsPb := designRunsToPb(ctx, page.Runs)
	s.joinDesignRunInputMedia(ctx, runsPb)
	resp := &pb_admin.ListDesignRunsResponse{
		Runs:          runsPb,
		Batches:       designBatchesToPb(page.Batches),
		NextPageToken: design.EncodePageToken(page.NextCursor, page.NextBatchCursor, includeArchived),
	}
	s.stripDesignCosting(ctx, resp.Runs, nil)
	return resp, nil
}

// GetDesignEditLayer reads ONE layer WITH its strokes — the only place strokes are served, and the
// only place the layer's PIXELS are resolved.
//
// ОБА ТЯЖЁЛЫХ КАНАЛА ОТДАЮТСЯ ЗДЕСЬ И ТОЛЬКО ЗДЕСЬ, и это одна и та же граница, прочитанная с двух
// сторон. `strokes` придерживаются в полосе, потому что 512 KB на слой × несколько слоёв — это
// мегабайты на отрисовку списка миниатюр. Байты растра придерживаются там же по обратному доводу:
// полоса не рисует пиксели слоя НИГДЕ (её плитки — картинки прогонов и партий), а нужный ей факт
// «закрашен или нет» уже отвечает сам `raster_media_id`. Соединение в полосе купило бы чтение медиа
// на КАЖДОЕ открытие вкладки ради URL, который некому нарисовать.
//
// Редактор же открывает ОДИН слой и есть единственный экран, которому байты нужны: без них он
// выбирает между отказом и записью копии подложки поверх вчерашней живописи.
func (s *Server) GetDesignEditLayer(ctx context.Context, req *pb_admin.GetDesignEditLayerRequest) (*pb_admin.GetDesignEditLayerResponse, error) {
	layer, err := s.repo.Design().GetEditLayer(ctx, int(req.GetTechCardId()), int(req.GetLayerId()))
	if err != nil {
		return nil, designError(ctx, "failed to read the design edit layer", err, nil)
	}
	pb := designLayerToPb(*layer, true)
	s.joinDesignLayerRasterMedia(ctx, []*pb_common.DesignEditLayer{pb})
	return &pb_admin.GetDesignEditLayerResponse{Layer: pb}, nil
}

// ─────────────────────────── the bench ───────────────────────────

// SetDesignBenchSlot places, displaces or unmarks a plate.
func (s *Server) SetDesignBenchSlot(ctx context.Context, req *pb_admin.SetDesignBenchSlotRequest) (*pb_admin.SetDesignBenchSlotResponse, error) {
	ref, err := designSlotRefFromPb(req.GetSlot())
	if err != nil {
		return nil, err
	}
	slot, err := s.repo.Design().SetBenchSlot(ctx, entity.DesignBenchSlotSet{
		TechCardId:      int(req.GetTechCardId()),
		Slot:            ref,
		PictureId:       int(req.GetPictureId()),
		ExpectedSlotRev: int(req.GetExpectedSlotRev()),
		NewDetailName:   strings.TrimSpace(req.GetNewDetailName()),
		Actor:           designActor(ctx),
	})
	if err != nil {
		return nil, designError(ctx, "failed to set the design bench slot", err, designSlotDetails(slot))
	}
	return &pb_admin.SetDesignBenchSlotResponse{Slot: designSlotToPb(*slot)}, nil
}

// SetDesignDetailKept marks a stale flat detail kept, or takes the mark off (0400, 82-INPUT-REDESIGN
// §5). «discard» is SetDesignBenchSlot with picture_id = 0, not this verb.
func (s *Server) SetDesignDetailKept(ctx context.Context, req *pb_admin.SetDesignDetailKeptRequest) (*pb_admin.SetDesignDetailKeptResponse, error) {
	if req.GetTechCardId() <= 0 || req.GetSlotId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "tech_card_id and slot_id are required")
	}
	if req.GetAgainstRunId() < 0 {
		return nil, status.Error(codes.InvalidArgument, "against_run_id must be ≥ 0")
	}
	slot, err := s.repo.Design().SetDetailKept(ctx, entity.DesignDetailKeptSet{
		TechCardId:   int(req.GetTechCardId()),
		SlotId:       int(req.GetSlotId()),
		Keep:         req.GetKeep(),
		AgainstRunId: int(req.GetAgainstRunId()),
		Actor:        designActor(ctx),
	})
	if err != nil {
		return nil, designError(ctx, "failed to set the kept mark of the design detail", err, nil)
	}
	return &pb_admin.SetDesignDetailKeptResponse{Slot: designSlotToPb(*slot)}, nil
}

// DeleteDesignDetailSlot removes an EMPTY detail slot that no version quotes.
func (s *Server) DeleteDesignDetailSlot(ctx context.Context, req *pb_admin.DeleteDesignDetailSlotRequest) (*pb_admin.DeleteDesignDetailSlotResponse, error) {
	if err := s.repo.Design().DeleteDetailSlot(ctx, int(req.GetSlotId())); err != nil {
		return nil, designError(ctx, "failed to delete the design detail slot", err, nil)
	}
	return &pb_admin.DeleteDesignDetailSlotResponse{}, nil
}

// SetDesignReferenceRole states which side of the garment a reference is about; an empty role
// clears it and the response then carries no reference.
func (s *Server) SetDesignReferenceRole(ctx context.Context, req *pb_admin.SetDesignReferenceRoleRequest) (*pb_admin.SetDesignReferenceRoleResponse, error) {
	// ЗАПИСКА ИМЕЕТ ПОТОЛОК, ПОТОМУ ЧТО ОНА ПИТАЕТ СНИМОК, А НЕ ТОЛЬКО ЭКРАН.
	//
	// Она уезжает в `design_run.inputs` каждого прогона, который эту картинку возьмёт
	// (DesignInputRef.note), и там ЗАМЕРЗАЕТ. Колонка объявлена TEXT — до 64 KB на одну записку, —
	// а весь снимок ограничен теми же 64 KB на ДВАДЦАТЬ ЧЕТЫРЕ референса; без этого потолка одна
	// записка съедала бы снимок целиком, и отказ приходил бы человеку не про его текст, а про число
	// байтов JSON, которого он не видит.
	//
	// ⚠ ОТКАЗ, А НЕ ОБРЕЗКА, и это правило волны, а не вкус: обрезанная копия утверждала бы в
	// истории слова, которых человек не писал. Считаются РУНЫ, а не байты: кириллическая записка
	// иначе упиралась бы в потолок вдвое раньше латинской.
	if n := len([]rune(req.GetNote())); n > designMaxRefNoteRunes {
		return nil, status.Errorf(codes.InvalidArgument,
			"note is %d characters; the ceiling is %d", n, designMaxRefNoteRunes)
	}
	// front_flat / back_flat / mood are the snapshot's own roles of a flat run (81-FINAL-MODES); a card
	// reference wearing one would be indistinguishable from them.
	if role := strings.TrimSpace(req.GetRole()); entity.IsDesignRefRoleReserved(role) {
		return nil, designRefusal(codes.InvalidArgument, "role_reserved",
			fmt.Sprintf("«%s» is a role the server gives a flat run's pictures; pick a side of the garment", role),
			map[string]string{"role": role})
	}
	ref, err := s.repo.Design().SetReferenceRole(ctx, entity.DesignReferenceRole{
		TechCardId: int(req.GetTechCardId()),
		MediaId:    int(req.GetMediaId()),
		Role:       strings.TrimSpace(req.GetRole()),
		// The note rides on the SAME upsert as the role — one row, one write. An empty note on a
		// row that keeps its role clears the note; an empty ROLE deletes the row and takes the
		// note with it, because the row is the role's existence.
		Note: strings.TrimSpace(req.GetNote()),
		// ОТСУТСТВИЕ ПОЛЯ — НЕ ПУСТАЯ СТРОКА. `req.Note == nil` значит «вызывающий про записку
		// ничего не сказал»; GetNote() вернул бы на этом месте "" и был бы неотличим от «сотри».
		// Читать это надо ИМЕННО с указателя, до всякого GetNote.
		NoteOmitted: req.Note == nil,
		// КАКОЙ ИМЕННО ДЕТАЛИ этот референс (0360, J-9). НОЛЬ ЗДЕСЬ — «ПРО СЛОТ НИЧЕГО НЕ
		// СКАЗАНО», И НИКОГДА «СОТРИ»: proto3 не отличает незаполненный int32 от нуля, и вкладка,
		// которая правит ЗАПИСКУ и о детали не думает вовсе, стёрла бы связь без единого жеста
		// человека. Третье состояние здесь берётся не из `optional`, а из самого значения — «ноль
		// значит оставить» — потому что «очистить» уже сказано другим полем (роль перестаёт быть
		// `detail`), и второго правописания у него быть не должно.
		DetailSlotId: int(req.GetDetailSlotId()),
		Ordinal:      int(req.GetOrdinal()),
		Actor:        designActor(ctx),
	})
	if err != nil {
		return nil, designError(ctx, "failed to set the design reference role", err, nil)
	}
	resp := &pb_admin.SetDesignReferenceRoleResponse{}
	if ref != nil {
		resp.Reference = designReferenceToPb(*ref)
	}
	s.fileTechCard(ctx, int(req.GetTechCardId()))
	return resp, nil
}

// SetDesignReferenceHeld takes a labelled board picture out of the prompt or puts it back (109 §4).
// Putting back a model's detail photo whose slot went with the hold leaves its label pending: the
// sync is kicked here so the photo is read again now, not at the next save.
func (s *Server) SetDesignReferenceHeld(ctx context.Context, req *pb_admin.SetDesignReferenceHeldRequest) (*pb_admin.SetDesignReferenceHeldResponse, error) {
	ref, err := s.repo.Design().SetReferenceHeld(ctx, entity.DesignReferenceHold{
		TechCardId: int(req.GetTechCardId()),
		MediaId:    int(req.GetMediaId()),
		Held:       req.GetHeld(),
		Actor:      designActor(ctx),
	})
	if err != nil {
		return nil, designError(ctx, "failed to hold the design reference", err, nil)
	}
	resp := &pb_admin.SetDesignReferenceHeldResponse{}
	if ref != nil {
		resp.Reference = designReferenceToPb(*ref)
		if designHeldPutBackRereads(req.GetHeld(), *ref) {
			s.designBoardLabelKick(ctx, int(req.GetTechCardId()))
		}
	}
	return resp, nil
}

// designHeldPutBackRereads — a put-back left the model's label pending (its detail slot went with the
// hold), so the photo must be read again now.
func designHeldPutBackRereads(held bool, ref entity.DesignReference) bool {
	return !held && entity.IsDesignLabelByModel(ref.LabelSource) && ref.LabelState == entity.DesignLabelStatePending
}

// ─────────────────────────── pictures ───────────────────────────

// RegisterDesignUpload files ONE gesture as one batch plus its pictures.
func (s *Server) RegisterDesignUpload(ctx context.Context, req *pb_admin.RegisterDesignUploadRequest) (*pb_admin.RegisterDesignUploadResponse, error) {
	if len(req.GetItems()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "an upload batch needs at least one item")
	}
	if strings.TrimSpace(req.GetClientRequestId()) == "" {
		return nil, status.Error(codes.InvalidArgument, "client_request_id is required")
	}
	items := make([]entity.DesignUploadItem, 0, len(req.GetItems()))
	for i, it := range req.GetItems() {
		if it.GetGhostView() != "" && !entity.IsDesignGhostView(it.GetGhostView()) {
			return nil, status.Errorf(codes.InvalidArgument,
				"items.%d.ghost_view %q is not a view of the garment", i, it.GetGhostView())
		}
		// РОД ФАЙЛА ЕДЕТ В СТОР, А НЕ НА ПОЛ. Он объявлен на проводе УТВЕРЖДЕНИЕМ, а не догадкой
		// («the uploader knows whether the file they are dragging in is a line drawing or a colour
		// render, and nothing downstream can recover it from the pixels»), и стор его ждёт:
		// pictures.go валидирует род, пишет его в колонку и выводит из него род целевого слота.
		//
		// ЧЕМ МОЛЧАНИЕ ЗДЕСЬ СТОИЛО. Отброшенный род читался как `flat` (DesignKindOrFlat), и
		// рендер, загруженный руками, ложился в полосу флэтом: (а) гейт `pic.Kind != kind`
		// пропускал цветной рендер во флэт-слот, и минт печатал его на ТЕХНИЧЕСКОМ ЛИСТЕ без
		// единого отказа; (б) счётчик W-13 его не видел, дверь 3D рисовалась закрытой, а
		// StartDesignRun(threed) отказывал — хотя рендер на карточке был.
		//
		// ⚠ СЛОВАРЬ ЗДЕСЬ УЖЕ, ЧЕМ СЛОВАРЬ КАДРОВ, И ЭТО НЕ ПЕДАНТИЗМ. `freeform` и `cutout` — роды
		// ВЫХОДА: их шапки прямо говорят, что таким кадром нельзя стать загрузкой руками, и на этом
		// утверждении стоит запрос выходов полосы. До сужения непрозрачный JPEG, загруженный с
		// `kind: "cutout"`, вставал в ленту кадром выреза — с провенансом «это вырезано» и без
		// единого прохода проверки альфы, которая существует ровно затем, чтобы такую картинку не
		// принять даже от поставщика. Довод целиком — у entity.IsDesignUploadKind.
		if it.GetKind() != "" && !entity.IsDesignUploadKind(it.GetKind()) {
			return nil, status.Errorf(codes.InvalidArgument,
				"items.%d.kind %q is not a kind of picture that can be uploaded by hand: "+
					"%s, %s, %s and %s are, while %s and %s exist only as the OUTPUT of a run",
				i, it.GetKind(),
				entity.DesignPictureKindFlat, entity.DesignPictureKindRender,
				entity.DesignPictureKindThreed, entity.DesignPictureKindPattern,
				entity.DesignPictureKindFreeform, entity.DesignPictureKindCutout)
		}
		// ОБЪЯВЛЕННОЕ МУЛЬТИВЬЮ (D-26) — ФОРМА ПРОВЕРЯЕТСЯ У ДВЕРИ, С ИМЕНЕМ ПОЛЯ. Стор проверяет то
		// же самое (checkUploadCompositeViews) — он последнее место, которое ещё может отказать, — но
		// его отказ приходит без индекса элемента, а человеку чинить конкретную строку пачки.
		if n := len(it.GetCompositeViews()); n > 0 {
			if n == 1 {
				return nil, status.Errorf(codes.InvalidArgument,
					"items.%d.composite_views names one view %q — one view is a ghost_view, not a composite",
					i, it.GetCompositeViews()[0])
			}
			if it.GetGhostView() != "" {
				return nil, status.Errorf(codes.InvalidArgument,
					"items.%d.composite_views and items.%d.ghost_view %q together — a composite has no single view",
					i, i, it.GetGhostView())
			}
			for j, v := range it.GetCompositeViews() {
				if !entity.IsDesignGhostView(v) {
					return nil, status.Errorf(codes.InvalidArgument,
						"items.%d.composite_views.%d %q is not a view of the garment", i, j, v)
				}
			}
		}
		items = append(items, entity.DesignUploadItem{
			MediaId: int(it.GetMediaId()), GhostView: it.GetGhostView(), Kind: it.GetKind(),
			// Колорвей — утверждение загружающего, как и род (0356); сторожа (ось рода, граница
			// карточки) стоят в сторе, в той же транзакции, что вставка.
			ColorwayId: int(it.GetColorwayId()),
			// Мультивью и «только для показа» — тоже утверждения загружающего (D-26, D-24).
			// Композит в слот не встаёт: `target` на таком элементе отказывает `composite_plate`
			// тем же сторожем и в той же транзакции, что и лист прогона (store/design/bench.go).
			CompositeViews: it.GetCompositeViews(),
			DisplayOnly:    it.GetDisplayOnly(),
		})
	}
	in := entity.DesignBatchRegister{
		TechCardId:      int(req.GetTechCardId()),
		ClientRequestId: strings.TrimSpace(req.GetClientRequestId()),
		Items:           items,
		ExpectedSlotRev: int(req.GetExpectedSlotRev()),
		// T15: the name of a detail slot that `target` mints — without it a mint-from-media in one
		// call was refused detail_name_required. Trimmed exactly as in SetDesignBenchSlot.
		NewDetailName: strings.TrimSpace(req.GetNewDetailName()),
		Actor:         designActor(ctx),
	}
	if req.GetTarget() != nil {
		ref, err := designSlotRefFromPb(req.GetTarget())
		if err != nil {
			return nil, err
		}
		in.Target = &ref
	}
	res, err := s.repo.Design().RegisterBatch(ctx, in)
	if err != nil {
		return nil, designError(ctx, "failed to register the design upload", err, nil)
	}
	resp := &pb_admin.RegisterDesignUploadResponse{
		Batch:    designBatchToPb(res.Batch),
		Pictures: designPicturesToPb(res.Pictures),
	}
	if res.Slot != nil {
		resp.Slot = designSlotToPb(*res.Slot)
	}
	s.fileTechCard(ctx, int(req.GetTechCardId()))
	return resp, nil
}

// HideDesignPicture is the only persistent verb for picture invisibility.
func (s *Server) HideDesignPicture(ctx context.Context, req *pb_admin.HideDesignPictureRequest) (*pb_admin.HideDesignPictureResponse, error) {
	pic, err := s.repo.Design().HidePicture(ctx, int(req.GetPictureId()), req.GetHidden(), designActor(ctx))
	if err != nil {
		return nil, designError(ctx, "failed to set design picture visibility", err, nil)
	}
	return &pb_admin.HideDesignPictureResponse{Picture: designPictureToPb(*pic)}, nil
}

// UndoDesignEdit takes back the current version of an edit chain (T28 v2).
func (s *Server) UndoDesignEdit(ctx context.Context, req *pb_admin.UndoDesignEditRequest) (*pb_admin.UndoDesignEditResponse, error) {
	in, err := designEditChainStepRequest(ctx, req.GetPictureId(), req.GetExpectedCurrentId(), req.GetExpectedTargetId(), req.GetIdempotencyKey())
	if err != nil {
		return nil, err
	}
	res, err := s.repo.Design().UndoEdit(ctx, in)
	if err != nil {
		return nil, designError(ctx, "failed to undo the design edit", err, nil)
	}
	return &pb_admin.UndoDesignEditResponse{Chain: designEditChainToPb(res)}, nil
}

// RedoDesignEdit brings back the undone link after the current version (T28 v2).
func (s *Server) RedoDesignEdit(ctx context.Context, req *pb_admin.RedoDesignEditRequest) (*pb_admin.RedoDesignEditResponse, error) {
	in, err := designEditChainStepRequest(ctx, req.GetPictureId(), req.GetExpectedCurrentId(), req.GetExpectedTargetId(), req.GetIdempotencyKey())
	if err != nil {
		return nil, err
	}
	res, err := s.repo.Design().RedoEdit(ctx, in)
	if err != nil {
		return nil, designError(ctx, "failed to redo the design edit", err, nil)
	}
	return &pb_admin.RedoDesignEditResponse{Chain: designEditChainToPb(res)}, nil
}

func designEditChainStepRequest(ctx context.Context, pictureID, expected, target int32, key string) (entity.DesignEditChainStepRequest, error) {
	key = strings.TrimSpace(key)
	if pictureID <= 0 || expected <= 0 || target <= 0 {
		return entity.DesignEditChainStepRequest{}, status.Error(codes.InvalidArgument,
			"picture_id, expected_current_id and expected_target_id are required")
	}
	if key == "" {
		return entity.DesignEditChainStepRequest{}, status.Error(codes.InvalidArgument, "idempotency_key is required")
	}
	if len([]rune(key)) > entity.DesignRequestKeyMaxRunes {
		return entity.DesignEditChainStepRequest{}, status.Errorf(codes.InvalidArgument,
			"idempotency_key is longer than %d characters", entity.DesignRequestKeyMaxRunes)
	}
	return entity.DesignEditChainStepRequest{
		PictureId: int(pictureID), ExpectedCurrentId: int(expected), ExpectedTargetId: int(target),
		IdempotencyKey: key, Actor: designActor(ctx),
	}, nil
}

func designEditChainToPb(res *entity.DesignEditChainResult) *pb_admin.DesignEditChainState {
	out := &pb_admin.DesignEditChainState{
		CurrentPictureId: int32(res.CurrentPictureId),
		Pictures:         designPicturesToPb(res.Pictures),
		Slots:            make([]*pb_common.DesignBenchSlot, 0, len(res.Slots)),
	}
	for _, sl := range res.Slots {
		out.Slots = append(out.Slots, designSlotToPb(sl))
	}
	return out
}

// DeleteDesignPicture removes a derived picture FOR GOOD (O-68, D-74). The rows go in the store's
// transaction; the media rows and the objects behind them go HERE, after the commit, per media and
// best-effort, and the answer says which went and which stayed. The write gate is HideDesignPicture's:
// the store reads the row and refuses what it refuses; nothing stricter is invented here.
func (s *Server) DeleteDesignPicture(ctx context.Context, req *pb_admin.DeleteDesignPictureRequest) (*pb_admin.DeleteDesignPictureResponse, error) {
	actor := designActor(ctx)
	res, err := s.repo.Design().DeletePicture(ctx, int(req.GetPictureId()), actor)
	if err != nil {
		return nil, designError(ctx, "failed to delete the design picture", err, nil)
	}
	deleted, kept := s.designDropMedia(ctx, res)
	// The only trace of who deleted what: the rows are gone and the band has no audit table.
	slog.Default().InfoContext(ctx, "design picture deleted for good",
		slog.Int("picture_id", int(req.GetPictureId())), slog.String("actor", actor),
		slog.Any("picture_ids", res.PictureIds), slog.Any("deleted_media_ids", deleted),
		slog.Any("kept_media_ids", kept))
	return &pb_admin.DeleteDesignPictureResponse{
		DeletedPictureIds: intsToInt32(res.PictureIds),
		DeletedMediaIds:   intsToInt32(deleted),
		KeptMediaIds:      intsToInt32(kept),
	}, nil
}

// designDropMedia takes the media of deleted pictures out of `media` and out of the bucket, one by
// one, AFTER the rows are gone. DeleteMediaByIdIfUnused decides and deletes under one lock and
// refuses anything still referenced (the files library, another card, a second role on this card):
// that media is KEPT. A row that went but whose objects could not be removed is KEPT too, and
// logged — the person is told a file stayed, not that all is clean.
//
// ON context.WithoutCancel: the picture rows are already committed. A client gone at this point
// (closed tab, ingress timeout) would cancel the handler's context, the media delete would refuse
// on BeginTx, and the rows and objects would be orphans forever — there is no sweeper for them.
// Each media gets its own short budget, as the closing writes of a run do.
func (s *Server) designDropMedia(ctx context.Context, res *entity.DesignPictureDeletion) (deleted, kept []int) {
	deleted, kept = []int{}, []int{}
	base := context.WithoutCancel(ctx)
	for _, id := range res.MediaIds {
		if !s.designDropOneMedia(base, id, res.Media[id]) {
			kept = append(kept, id)
			continue
		}
		deleted = append(deleted, id)
	}
	return deleted, kept
}

// designDropOneMedia — one media: the row, then its objects. True only when both are gone (a row
// that was already missing counts as gone: nothing references it and nothing backs it).
func (s *Server) designDropOneMedia(base context.Context, id int, row entity.MediaFull) bool {
	ctx, cancel := context.WithTimeout(base, designCloseWriteBudget)
	defer cancel()
	gone, refs, err := s.repo.Media().DeleteMediaByIdIfUnused(ctx, id)
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to delete the media of a deleted design picture",
			slog.Int("media_id", id), slog.String("err", err.Error()))
		return false
	}
	if !gone {
		slog.Default().InfoContext(ctx, "the media of a deleted design picture is still held elsewhere",
			slog.Int("media_id", id), slog.Int("refs", len(refs)))
		return false
	}
	urls := designMediaURLs(row.MediaItem)
	if len(urls) == 0 {
		return true
	}
	if err := s.bucket.DeleteObjects(ctx, urls...); err != nil {
		slog.Default().ErrorContext(ctx, "failed to drop the objects of a deleted design picture",
			slog.Int("media_id", id), slog.String("err", err.Error()))
		return false
	}
	return true
}

// designMediaURLs — every object a media row addresses: full size, thumbnail, compressed. Empty
// urls are skipped; DeleteObjects ignores duplicates itself. The entity twin of the pb loop in
// designCompensateMedia.
func designMediaURLs(m entity.MediaItem) []string {
	urls := []string{}
	for _, u := range []string{m.FullSizeMediaURL, m.ThumbnailMediaURL, m.CompressedMediaURL} {
		if u != "" {
			urls = append(urls, u)
		}
	}
	return urls
}

// ArchiveDesignRun flips a presentational, reversible flag on a history row.
func (s *Server) ArchiveDesignRun(ctx context.Context, req *pb_admin.ArchiveDesignRunRequest) (*pb_admin.ArchiveDesignRunResponse, error) {
	run, err := s.repo.Design().ArchiveRun(ctx, int(req.GetRunId()), req.GetArchived(), designActor(ctx))
	if err != nil {
		return nil, designError(ctx, "failed to archive the design run", err, nil)
	}
	// Через ЕДИНСТВЕННУЮ дверь: собственная копия «конверсия + редакция денег» разошлась бы с
	// designRunResponse — ровно то расхождение, о котором предупреждает комментарий у той пары, и
	// вторая копия уже успела разойтись, потеряв join входных картинок.
	pb := s.designRunResponse(ctx, *run)
	return &pb_admin.ArchiveDesignRunResponse{Run: pb}, nil
}

// ─────────────────────────── edit layers ───────────────────────────

// SaveDesignEditLayer stores a vector layer under compare-and-set on its rev.
func (s *Server) SaveDesignEditLayer(ctx context.Context, req *pb_admin.SaveDesignEditLayerRequest) (*pb_admin.SaveDesignEditLayerResponse, error) {
	strokes := req.GetStrokes()
	if len(strokes) > design.MaxStrokesBytes {
		return nil, designError(ctx, "strokes too large",
			fmt.Errorf("%w: %d bytes, the ceiling is %d",
				entity.ErrDesignStrokesTooLarge, len(strokes), design.MaxStrokesBytes), nil)
	}
	// The column VALIDATES JSON, so an opaque or compressed payload would be refused by MySQL with
	// a raw 3140 naming a column. Checking here means the person is told what is wrong with what
	// they sent, in the same vocabulary as the size refusal.
	if len(strokes) > 0 && !json.Valid(strokes) {
		return nil, status.Error(codes.InvalidArgument, "strokes must be JSON")
	}
	layer, err := s.repo.Design().SaveEditLayer(ctx, entity.DesignEditLayerSave{
		TechCardId:  int(req.GetTechCardId()),
		LayerId:     int(req.GetLayerId()),
		BaseMediaId: int(req.GetBaseMediaId()),
		ExpectedRev: int(req.GetExpectedRev()),
		Strokes:     json.RawMessage(strokes),
		// THE PIXEL CHANNEL, WITH ITS THIRD STATE CARRIED THROUGH UNTOUCHED. Silence — neither
		// field set — must reach the store as «nothing was said», never as «clear»: a stroke-only
		// autosave or a stale tab would otherwise delete somebody's painting without a word. The
		// contradiction (both an id and a clear) is refused by the store, in one place, rather
		// than resolved differently here and there.
		RasterMediaId: int(req.GetRasterMediaId()),
		ClearRaster:   req.GetClearRaster(),
		Actor:         designActor(ctx),
	})
	if err != nil {
		return nil, designError(ctx, "failed to save the design edit layer", err, nil)
	}
	return &pb_admin.SaveDesignEditLayerResponse{Layer: designLayerToPb(*layer, true)}, nil
}

// FlattenDesignEditLayer records an ALREADY-RASTERISED image as a picture of the band.
//
// THE SERVER CREATES NO MEDIA HERE, and that is why this handler carries no compensation path
// while SplitDesignPicture does: the raster was produced and uploaded by the client through
// UploadContentImage (Р-2), and it arrives as a media id. Deleting that media when the flatten is
// refused would be an active harm — it would break the client's retry with the same id.
//
// «OVERWRITE» (0369, O-53) is replace_picture_id, carried through as is: the guards, the slot move
// and the replaced_by stamp are the store's, inside the flatten's own transaction, so a second copy
// of any of them here could only disagree with it. client_request_id (0370) likewise: trimmed here
// as every key of the band is, while the ceiling and the replay are the store's.
//
// technical_sheet AND hidden_picture (27.09) ARE THE STORE'S TOO, AND THIS HANDLER HAS NO PREFLIGHT
// FOR EITHER — ON PURPOSE. A preflight exists to refuse before byte work, and there is none here: the
// client rasterised and uploaded before this call. And a preflight would run BEFORE the store
// answers a replay by client_request_id — the first thing its transaction does — so a retry of the
// person's own successful overwrite could be refused (the defect 0370 removed): the original may be
// put on the sheet, or hidden, after the first attempt landed. The rules are read where they hold:
// inside the transaction, against the picture and the sheet as saved.
func (s *Server) FlattenDesignEditLayer(ctx context.Context, req *pb_admin.FlattenDesignEditLayerRequest) (*pb_admin.FlattenDesignEditLayerResponse, error) {
	pic, err := s.repo.Design().FlattenEditLayer(ctx, entity.DesignEditLayerFlatten{
		TechCardId:       int(req.GetTechCardId()),
		LayerId:          int(req.GetLayerId()),
		ExpectedRev:      int(req.GetExpectedRev()),
		MediaId:          int(req.GetMediaId()),
		ReplacePictureId: int(req.GetReplacePictureId()),
		ClientRequestId:  strings.TrimSpace(req.GetClientRequestId()),
		Actor:            designActor(ctx),
	})
	if err != nil {
		return nil, designError(ctx, "failed to flatten the design edit layer", err, nil)
	}
	return &pb_admin.FlattenDesignEditLayerResponse{Picture: designPictureToPb(*pic)}, nil
}

// ─────────────────────────── the split ───────────────────────────

// designSplitMaxSourceBytes bounds how much of a composite is pulled into memory to cut it. The
// upload path already caps a picture at ~40 MP; this is the byte-side twin of that bound so a
// corrupt or hostile object cannot be streamed into the process without limit.
const designSplitMaxSourceBytes = 64 << 20

// designCoordinateScale mirrors the card's annotation precision guard. It is not decoration: an
// eleven-byte coordinate with an exponent («1e-10000000») costs SECONDS of CPU to rescale, so the
// guard itself was once the attack. The exponent is checked after parsing (cheap) and BEFORE any
// comparison against the frame (expensive), and an out-of-scale value is REFUSED rather than
// rounded — rounding is the very rescale being defended against.
const designCoordinateScale = 6

// SplitDesignPicture cuts a composite into per-view pictures.
//
// THE BYTE WORK HAPPENS BEFORE THE TRANSACTION — read the original object, cut it, upload each
// crop — and that opens a window in which media rows exist with no owner. Three real things land
// in that window: an idempotent short-circuit, a lost race, an ordinary database error. The
// verbatim upload helper cleans up its bucket object only WHILE the media row does not yet exist;
// once AddMedia succeeds the row is the caller's responsibility, which begins exactly where the
// helper's ends.
//
// So every unsuccessful exit compensates: DeleteMediaByIdIfUnused for each media this call minted
// and nothing adopted. That helper is safe by construction — it deletes only what nothing
// references — so a transaction that DID commit leaves its pictures untouched. The compensation
// never masks the original error; that error is what is returned.
func (s *Server) SplitDesignPicture(ctx context.Context, req *pb_admin.SplitDesignPictureRequest) (*pb_admin.SplitDesignPictureResponse, error) {
	if len(req.GetFrames()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "a split needs at least one frame")
	}
	// ⚠ ТРЕБУЕТСЯ, НО НЕ ЧИТАЕТСЯ (бэклог, O-53 review): ключ доезжает до стора и там не хранится —
	// идемпотентность разреза сегодня держится на его видимых кусках (см. TODO в SplitPicture).
	// Требование оставлено намеренно: клиент ключ уже шлёт, и бэклогу есть что прочесть.
	if strings.TrimSpace(req.GetClientRequestId()) == "" {
		return nil, status.Error(codes.InvalidArgument, "client_request_id is required")
	}
	rects, err := designSplitRects(req.GetFrames())
	if err != nil {
		return nil, err
	}

	parent, err := s.repo.Design().GetPicture(ctx, int(req.GetPictureId()))
	if err != nil {
		return nil, designError(ctx, "failed to read the composite", err, nil)
	}
	// ЗАМЕНЁННЫЙ ЛИСТ НЕ РЕЖЕТСЯ (O-53 review) — ЗДЕСЬ ПРЕДПРОВЕРКА, А НЕ ПРАВИЛО. Правило стоит в
	// транзакции SplitPicture и авторитетно; здесь оно повторено только затем, чтобы отказ прозвучал
	// ДО байтовой работы — чтения оригинала, нарезки, заливки каждого куска и уборки их следом.
	// Голова цепочки ищется тем же обходом, что и в сторе (entity.DesignAlreadyReplaced), только
	// своими чтениями; лист, заменённый между этой проверкой и транзакцией, откажет уже стор.
	if err := entity.DesignSplitReplacedRefusal(*parent, func(id int) (entity.DesignPicture, error) {
		p, err := s.repo.Design().GetPicture(ctx, id)
		if err != nil {
			return entity.DesignPicture{}, err
		}
		return *p, nil
	}); err != nil {
		return nil, designError(ctx, "failed to split the design picture", err, nil)
	}
	// СПРЯТАННЫЙ КАДР НЕ РЕЖЕТСЯ (O-53 review, раунд 3) — тоже предпроверка того же правила
	// (entity.DesignSplitHiddenRefusal), авторитетного в транзакции SplitPicture, и в том же порядке:
	// заменённый и спрятанный кадр получает already_replaced с головой.
	if err := entity.DesignSplitHiddenRefusal(*parent); err != nil {
		return nil, designError(ctx, "failed to split the design picture", err, nil)
	}
	// COMPOSITENESS IS NOT A PRECONDITION, and the guard that demanded it was removed rather than
	// relaxed, because it could never be satisfied.
	//
	// `design_picture.composite_views` says «this one image has these views glued into it». Its only
	// writer was the arrival of a generative run, and generation is cut from this wave — so the
	// column is empty on every picture that can exist here. `DesignUploadItem` carries `media_id`
	// and `ghost_view` and nothing else, so a human who brings in one sheet holding front and back
	// has no way to declare it composite either. The check therefore refused EVERY split, which is
	// worse than no feature: the door opens and the server says «not a composite» about a picture
	// that plainly is one.
	//
	// What replaces it is the operator's own statement: `DesignSplitFrame.view_key` says what is on
	// each piece, one frame at a time, and `designSplitRects` already refuses frames that do not
	// describe a rectangle inside the source. Compositeness was a guess about the file; the frames
	// are a fact about the cut.
	if parent.Media == nil {
		return nil, status.Error(codes.FailedPrecondition, "the composite's file is gone")
	}

	src, err := s.designFetchImage(ctx, parent.Media.FullSizeMediaURL)
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to fetch the composite bytes",
			slog.String("err", err.Error()))
		return nil, status.Error(codes.FailedPrecondition, "the composite's file could not be read")
	}

	// minted collects everything this call created, so the compensation knows exactly what it may
	// take back. It is appended to as each upload succeeds, never rebuilt from a guess.
	var minted []*pb_common.MediaFull
	adopted := false
	defer func() {
		if adopted {
			return
		}
		s.designCompensateMedia(ctx, minted)
	}()

	frames := make([]entity.DesignSplitFrame, 0, len(rects))
	bounds := src.Bounds()
	for i, r := range rects {
		raw, err := designCropPNG(src, bounds, r)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "frames.%d: %v", i, err)
		}
		// ⚠ ИМЯ ОБЪЕКТА КАДРА УНИКАЛЬНО НА ПОПЫТКУ, И ЭТО ПОЧИНКА, А НЕ УКРАШЕНИЕ (D-18 круга 18).
		//
		// Здесь стояло `crop-<parentId>-<i>` — имя, ОДИНАКОВОЕ у любого разреза одного и того же
		// листа. А `uploadVerbatimImageObj` при провале загрузки МИНИАТЮРЫ убирает за собой первые
		// два варианта (`cleanupUploadedVariants(full, compressed)`) и оставляет третий. Значит
		// провалившаяся попытка и успешный повтор писали в ОДНИ И ТЕ ЖЕ ключи, и уборка первой
		// сносила объекты, на которые смотрит строка второй.
		//
		// ЗАМЕРЕНО НА БЕТЕ, а не выведено: из 28 кадров разреза у трёх (все — куски листа 75)
		// `-og.png` и `-compressed.webp` отдают 403 AccessDenied, а `-thumb.webp` — 200. S3 отвечает
		// AccessDenied и на ОТСУТСТВУЮЩИЙ ключ, когда у запрашивающего нет ListBucket, то есть двух
		// объектов из трёх просто нет. Плитка полосы берёт миниатюру и рисуется, зум и артефакты
		// берут полный размер и получают битый кадр — ровно то, что владелец видит на снимке.
		//
		// Метка времени в наносекундах — та же мера уникальности, которой пользуется вся остальная
		// библиотека (`20260903232243470bc65`), и её достаточно: два разреза одного листа в одну
		// наносекунду невозможны, потому что оба идут через один вызов этого метода.
		media, err := s.bucket.UploadContentImageVerbatim(ctx, raw, "design",
			fmt.Sprintf("crop-%d-%d-%d", parent.Id, i, time.Now().UTC().UnixNano()))
		if err != nil {
			slog.Default().ErrorContext(ctx, "failed to store a design crop",
				slog.String("err", err.Error()))
			return nil, status.Error(codes.Internal, "failed to store the crop")
		}
		minted = append(minted, media)
		frames = append(frames, entity.DesignSplitFrame{
			MediaId: int(media.GetId()), ViewKey: req.GetFrames()[i].GetViewKey(),
		})
	}

	pics, err := s.repo.Design().SplitPicture(ctx, entity.DesignSplitRequest{
		PictureId:       parent.Id,
		ClientRequestId: strings.TrimSpace(req.GetClientRequestId()),
		Frames:          frames,
		Actor:           designActor(ctx),
		ForInput:        req.GetForInput(),
	})
	if err != nil {
		return nil, designError(ctx, "failed to file the design crops", err, nil)
	}
	// Adoption is decided by what the transaction actually filed, not by "it returned no error":
	// an idempotent short-circuit returns the crops of an EARLIER split, and this call's fresh
	// uploads are then orphans that must still be swept.
	mintedIDs := make([]int, 0, len(minted))
	byID := make(map[int]*pb_common.MediaFull, len(minted))
	for _, m := range minted {
		mintedIDs = append(mintedIDs, int(m.GetId()))
		byID[int(m.GetId())] = m
	}
	adoptedIDs := make([]int, 0, len(pics))
	for _, p := range pics {
		adoptedIDs = append(adoptedIDs, p.MediaId)
	}
	var orphans []*pb_common.MediaFull
	for _, id := range design.OrphanedMedia(mintedIDs, adoptedIDs) {
		orphans = append(orphans, byID[id])
	}
	adopted = true
	if len(orphans) > 0 {
		s.designCompensateMedia(ctx, orphans)
	}
	s.fileTechCards(ctx, entity.TechCardFilingRef{DesignPictureId: int(req.GetPictureId())})
	return &pb_admin.SplitDesignPictureResponse{Pictures: designPicturesToPb(pics)}, nil
}

// designCompensateMedia takes back the media rows this call minted and nobody adopted, then drops
// the objects behind them. DeleteMediaByIdIfUnused decides and deletes under one lock and refuses
// anything still referenced, so it can never take a picture away from a transaction that landed.
//
// It is best-effort and LOUD: a failure here is logged, never returned, because the caller's own
// error is the one the person has to see.
func (s *Server) designCompensateMedia(ctx context.Context, minted []*pb_common.MediaFull) {
	for _, m := range minted {
		if m == nil || m.GetId() == 0 {
			continue
		}
		deleted, refs, err := s.repo.Media().DeleteMediaByIdIfUnused(ctx, int(m.GetId()))
		if err != nil {
			slog.Default().ErrorContext(ctx, "failed to compensate an orphaned design crop",
				slog.Int("media_id", int(m.GetId())), slog.String("err", err.Error()))
			continue
		}
		if !deleted {
			slog.Default().WarnContext(ctx, "an orphaned design crop was adopted meanwhile",
				slog.Int("media_id", int(m.GetId())), slog.Int("refs", len(refs)))
			continue
		}
		urls := []string{}
		if mi := m.GetMedia(); mi != nil {
			for _, v := range []*pb_common.MediaInfo{mi.GetFullSize(), mi.GetThumbnail(), mi.GetCompressed()} {
				if v.GetMediaUrl() != "" {
					urls = append(urls, v.GetMediaUrl())
				}
			}
		}
		if len(urls) > 0 {
			if err := s.bucket.DeleteObjects(ctx, urls...); err != nil {
				slog.Default().ErrorContext(ctx, "failed to drop the objects of an orphaned crop",
					slog.Int("media_id", int(m.GetId())), slog.String("err", err.Error()))
			}
		}
	}
}

// designFetchImage reads a managed object by the url stored on the media row and decodes it.
// The key comes from a DB row and only from a DB row; the segment gate lives in the bucket.
func (s *Server) designFetchImage(ctx context.Context, rawURL string) (image.Image, error) {
	raw, err := s.designFetchObject(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	return designDecodeImage(raw)
}

// designFetchObject — the BYTES of a managed object by the url stored on its media row, ≤
// designSplitMaxSourceBytes. Split out of designFetchImage for the phase-3 mask door, which must see
// the bytes (a verbatim PNG, not whatever decodes) before it decodes them.
func (s *Server) designFetchObject(ctx context.Context, rawURL string) ([]byte, error) {
	key, err := bucket.ObjectKeyFromStoredURL(rawURL)
	if err != nil {
		return nil, err
	}
	rc, size, err := bucket.OpenStoredObject(ctx, s.bucket, rawURL)
	if err != nil {
		return nil, fmt.Errorf("object %q: %w", key, err)
	}
	defer rc.Close()
	if size > designSplitMaxSourceBytes {
		return nil, fmt.Errorf("object %q is %d bytes, over the %d ceiling", key, size, designSplitMaxSourceBytes)
	}
	raw, err := io.ReadAll(io.LimitReader(rc, designSplitMaxSourceBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read object %q: %w", key, err)
	}
	if len(raw) > designSplitMaxSourceBytes {
		return nil, fmt.Errorf("object %q is over the %d byte ceiling", key, designSplitMaxSourceBytes)
	}
	return raw, nil
}

// designDecodeImage sniffs the format from the leading bytes rather than trusting anything
// declared. The full-size object of a media row is WebP when it came through the re-encoding
// upload and whatever was uploaded when it came through the verbatim one, so both must decode.
func designDecodeImage(raw []byte) (image.Image, error) {
	switch {
	case len(raw) >= 8 && bytes.Equal(raw[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'}):
		return png.Decode(bytes.NewReader(raw))
	case len(raw) >= 3 && raw[0] == 0xFF && raw[1] == 0xD8 && raw[2] == 0xFF:
		return jpeg.Decode(bytes.NewReader(raw))
	case len(raw) >= 12 && string(raw[0:4]) == "RIFF" && string(raw[8:12]) == "WEBP":
		return webp.Decode(bytes.NewReader(raw))
	case len(raw) >= 6 && (string(raw[:6]) == "GIF87a" || string(raw[:6]) == "GIF89a"):
		return gif.Decode(bytes.NewReader(raw))
	default:
		return nil, errors.New("unrecognised image format")
	}
}

// designUnitRect is one crop frame in normalised coordinates.
type designUnitRect struct{ x, y, w, h decimal.Decimal }

// designSplitRects validates every frame before a single byte is read. Validation first is not
// tidiness: reading and decoding a composite costs real memory, and a request that was never going
// to be accepted should not buy it.
func designSplitRects(frames []*pb_admin.DesignSplitFrame) ([]designUnitRect, error) {
	out := make([]designUnitRect, 0, len(frames))
	for i, f := range frames {
		x, err := designUnitInterval(fmt.Sprintf("frames.%d.x", i), f.GetX())
		if err != nil {
			return nil, err
		}
		y, err := designUnitInterval(fmt.Sprintf("frames.%d.y", i), f.GetY())
		if err != nil {
			return nil, err
		}
		w, err := designUnitInterval(fmt.Sprintf("frames.%d.w", i), f.GetW())
		if err != nil {
			return nil, err
		}
		h, err := designUnitInterval(fmt.Sprintf("frames.%d.h", i), f.GetH())
		if err != nil {
			return nil, err
		}
		if w.LessThanOrEqual(decimal.Zero) || h.LessThanOrEqual(decimal.Zero) {
			return nil, status.Errorf(codes.InvalidArgument, "frames.%d has no area", i)
		}
		if x.Add(w).GreaterThan(decimal.NewFromInt(1)) || y.Add(h).GreaterThan(decimal.NewFromInt(1)) {
			return nil, status.Errorf(codes.InvalidArgument, "frames.%d reaches outside the picture", i)
		}
		if f.GetViewKey() != "" && !entity.IsDesignGhostView(f.GetViewKey()) {
			return nil, status.Errorf(codes.InvalidArgument,
				"frames.%d.view_key %q is not a view of the garment", i, f.GetViewKey())
		}
		out = append(out, designUnitRect{x: x, y: y, w: w, h: h})
	}
	return out, nil
}

// designUnitInterval parses one normalised coordinate under the precision guard.
func designUnitInterval(field string, d *pb_decimal.Decimal) (decimal.Decimal, error) {
	if d == nil || d.GetValue() == "" {
		return decimal.Zero, nil
	}
	v, err := decimal.NewFromString(d.GetValue())
	if err != nil {
		return decimal.Zero, status.Errorf(codes.InvalidArgument,
			"%s is not a fraction of the picture from 0 to 1", field)
	}
	// Order is part of the defence: the exponent is checked after the (cheap) parse and before the
	// (expensive) comparison against the frame.
	if exp := v.Exponent(); exp < -designCoordinateScale {
		return decimal.Zero, status.Errorf(codes.InvalidArgument,
			"%s carries more than %d decimal places: the picture resolves nothing finer",
			field, designCoordinateScale)
	} else if exp > 0 {
		return decimal.Zero, status.Errorf(codes.InvalidArgument,
			"%s is written as an ordinary fraction from 0 to 1, not in exponent notation", field)
	}
	if v.LessThan(decimal.Zero) || v.GreaterThan(decimal.NewFromInt(1)) {
		return decimal.Zero, status.Errorf(codes.InvalidArgument,
			"%s is a fraction of the picture from 0 to 1", field)
	}
	return v, nil
}

// designCropPNG cuts one frame out of the decoded source, squares it on white (T25,
// designSquarePiece) and encodes it as PNG. Its only caller is SplitDesignPicture.
//
// PNG, and not the source's own format, because the cut must be LOSSLESS: re-encoding a JPEG
// composite as JPEG would add a generation of loss to every crop, and a flat that gets printed
// cannot afford one. The bytes then go up the verbatim path, so what is stored is exactly what was
// cut.
func designCropPNG(src image.Image, bounds image.Rectangle, r designUnitRect) ([]byte, error) {
	w := decimal.NewFromInt(int64(bounds.Dx()))
	h := decimal.NewFromInt(int64(bounds.Dy()))
	x0 := bounds.Min.X + int(r.x.Mul(w).IntPart())
	y0 := bounds.Min.Y + int(r.y.Mul(h).IntPart())
	x1 := bounds.Min.X + int(r.x.Add(r.w).Mul(w).IntPart())
	y1 := bounds.Min.Y + int(r.y.Add(r.h).Mul(h).IntPart())
	if x1 > bounds.Max.X {
		x1 = bounds.Max.X
	}
	if y1 > bounds.Max.Y {
		y1 = bounds.Max.Y
	}
	if x1-x0 < 1 || y1-y0 < 1 {
		return nil, errors.New("the frame is smaller than one pixel of the source")
	}
	rect := image.Rect(x0, y0, x1, y1)
	type subImager interface {
		SubImage(r image.Rectangle) image.Image
	}
	var cropped image.Image
	if si, ok := src.(subImager); ok {
		cropped = si.SubImage(rect)
	} else {
		// A decoder that hands back an image without SubImage still has to be cuttable, so the
		// pixels are copied. Correctness first; this path is not the common one.
		dst := image.NewNRGBA(image.Rect(0, 0, rect.Dx(), rect.Dy()))
		for y := 0; y < rect.Dy(); y++ {
			for x := 0; x < rect.Dx(); x++ {
				dst.Set(x, y, src.At(rect.Min.X+x, rect.Min.Y+y))
			}
		}
		cropped = dst
	}
	// T25: the piece comes out SQUARE — the garment tightened and centred on white with an 8 %
	// margin (designSquarePiece). A frame with no garment in it keeps the plain crop.
	if sq, ok := designSquarePiece(cropped); ok {
		cropped = sq
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, cropped); err != nil {
		return nil, fmt.Errorf("encode crop: %w", err)
	}
	return buf.Bytes(), nil
}

// ─────────────────────────── costing ───────────────────────────

// stripDesignCosting redacts every money field of the band from an account without costing:read.
//
// THE BUDGET BAR IS REMOVED WHOLE rather than blanked. A bar with empty numbers in it reads as
// «the budget is zero», which is a different and false statement — the honest rendering of «you
// may not see this» is no bar at all.
func (s *Server) stripDesignCosting(ctx context.Context, runs []*pb_common.DesignRun, budget *pb_common.DesignBudget) {
	if read, _ := s.costingAccess(ctx); read {
		return
	}
	for _, r := range runs {
		if r == nil {
			continue
		}
		r.PriceEstimate = nil
		r.PriceActual = nil
		for _, a := range r.Attempts {
			if a != nil {
				a.Price = nil
			}
		}
	}
	if budget != nil {
		budget.Spent = nil
		budget.Reserved = nil
	}
}

// ─────────────────────────── conversions ───────────────────────────

// designSlotRefFromPb turns the wire's oneof into the store's address.
//
// `view_key = "detail"` means MINT A NEW DETAIL SLOT — that is the only form the oneof can carry,
// since it cannot send a view and an id at once, and a detail's identity is its minted id rather
// than its name. The name is then required, and the refusal for a missing one already exists.
//
// РОД — ВТОРАЯ ПОЛОВИНА АДРЕСА (0349), И ОН ЧИТАЕТСЯ ЗДЕСЬ. Без него двухосный верстак по проводу
// НЕ СУЩЕСТВОВАЛ: всякий адрес приезжал в стор с пустым родом, то есть `flat`, — значит
// SetDesignBenchSlot с родом `render` молча спрашивал про флэт-слот, гейт `pic.Kind != kind`
// отказывал любому рендеру в любом слоте, и цепочка «флэты → рендер в слот → 3D» была непроходима:
// designInputSlots для 3D ищет слоты рода `render`, а завести их не мог никто.
//
// ⚠ ПРИ АДРЕСАЦИИ ПО slot_id РОД ИГНОРИРУЕТСЯ, И ЭТО СЛОВО КОНТРАКТА, а не упрощение: «a minted
// id already names its bench, and a kind disagreeing with it would be a contradiction nobody could
// adjudicate». Поэтому он и не переносится в адрес — противоречие, которого нет в структуре,
// нельзя послать. Сторона стора держит вторую половину этого правила (setBenchSlotTx сверяет род
// кадра с родом САМОЙ СТРОКИ слота).
func designSlotRefFromPb(ref *pb_admin.DesignBenchSlotRef) (entity.DesignSlotRef, error) {
	if ref == nil {
		return entity.DesignSlotRef{}, status.Error(codes.InvalidArgument,
			"a bench slot must be addressed by view_key or slot_id")
	}
	if ref.GetKind() != "" && !entity.IsDesignPictureKind(ref.GetKind()) {
		return entity.DesignSlotRef{}, status.Errorf(codes.InvalidArgument,
			"slot.kind %q is not a kind of design bench", ref.GetKind())
	}
	cw := entity.DesignColorwayRef(ref.GetColorwayId())
	if !cw.Valid() {
		return entity.DesignSlotRef{}, status.Errorf(codes.InvalidArgument,
			"slot.colorway_id %d is neither a colourway id, 0 (not stated) nor %d (the colourway-less bench)",
			ref.GetColorwayId(), entity.DesignColorwayUnattributed)
	}
	switch v := ref.GetSlot().(type) {
	case *pb_admin.DesignBenchSlotRef_ViewKey:
		if !entity.IsDesignGhostView(v.ViewKey) {
			return entity.DesignSlotRef{}, status.Errorf(codes.InvalidArgument,
				"slot.view_key %q is not a view of the garment", v.ViewKey)
		}
		// КОЛОРВЕЙ ЕДЕТ В СТОР ВМЕСТЕ С РОДОМ — вторая половина адреса рендер-верстака (0356).
		// Выброшенный здесь, он молча адресовал бы безколорвейный верстак, и рендеры всех
		// колорвеев легли бы в один — ровно дефект, ради которого ось и заводилась.
		return entity.DesignSlotRef{ViewKey: v.ViewKey, Kind: ref.GetKind(), ColorwayId: cw}, nil
	case *pb_admin.DesignBenchSlotRef_SlotId:
		if v.SlotId <= 0 {
			return entity.DesignSlotRef{}, status.Error(codes.InvalidArgument, "slot.slot_id must be positive")
		}
		// ⚠ КОЛОРВЕЙ ЕДЕТ И ЗДЕСЬ, В ОТЛИЧИЕ ОТ РОДА (D2). Выбросить его значило бы ответить OK
		// на просьбу, которая не исполнена: `slot_id` флэтового слота с `colorway_id: 5` — это
		// противоречие, и молчание о нём ровно так же не отличимо от согласия, как молчаливый
		// сброс колорвея у флэта, от которого эта же волна отказалась на всех остальных дверях.
		// Рассудить противоречие ЕСТЬ ЧЕМ: строка слота лежит в базе, её и спрашивает
		// setBenchSlotTx — colorway_forbidden у безосного верстака, colorway_mismatch у чужого
		// колорвея. Ноль по-прежнему значит «не назвал» и по-прежнему игнорируется, поэтому
		// сегодняшний клиент (он колорвея при адресации по id не шлёт) не сдвинулся ни на бит.
		//
		// РОД (`kind`) при этом ОСТАВЛЕН ИГНОРИРУЕМЫМ. Довод против него ТОТ ЖЕ — противоречие
		// рассудить есть чем, строка слота знает свой род, — но его поведение уехало на прод
		// с 0349 и записано словом контракта в admin.proto; менять его вместе с новой осью
		// значило бы спрятать смену старого контракта внутри волны про другое. Долг записан.
		return entity.DesignSlotRef{SlotId: int(v.SlotId), ColorwayId: cw}, nil
	default:
		return entity.DesignSlotRef{}, status.Error(codes.InvalidArgument,
			"a bench slot must be addressed by view_key or slot_id")
	}
}

// designBenchForColorway — верстак ОДНОГО колорвея (0356). Селектор приезжает как
// entity.DesignColorwayRef, и у него ТРИ исхода, а не два:
//
//	не назван (0/отсутствует) — полоса отдаётся ЦЕЛИКОМ, как всегда отдавалась и как её читает
//	                            всякий сегодняшний клиент;
//	назван колорвей (>0)      — флэтовые слоты (у флэта колорвея нет по существу, он относится ко
//	                            ВСЕМ цветам) плюс слоты именно этого колорвея;
//	назван -1                 — флэтовые слоты плюс НЕАТРИБУТИРОВАННЫЙ рендер-верстак.
//
// ⚠ ТРЕТИЙ ИСХОД — И ЕСТЬ ПРАВКА (D3). Пока «не назван» и «безколорвейный» делили ноль, назвать
// безколорвейный верстак было НЕЧЕМ: он законный, вечный и выбираемый (3D без колорвея читает
// ровно его), но пикер колорвеев на экране 3D не мог его показать — «все» и «этот» отвечали одним
// и тем же. Ноль оставлен «всей полосой» намеренно: любой другой выбор сдвинул бы поведение
// каждого уже написанного вызова.
//
// Неатрибутированный верстак в ЧУЖОЙ, именованный колорвей не входит ни при каком селекторе:
// атрибуцию фильтром не выдумывают.
func designBenchForColorway(in []entity.DesignBenchSlot, sel entity.DesignColorwayRef) []entity.DesignBenchSlot {
	if !sel.Stated() {
		return in
	}
	want := sel.Id()
	out := make([]entity.DesignBenchSlot, 0, len(in))
	for _, s := range in {
		if !entity.DesignPictureKindTakesColorway(s.Kind) ||
			entity.DesignColorwayOrNone(s.ColorwayId) == want {
			out = append(out, s)
		}
	}
	return out
}

func intsToInt32(in []int) []int32 {
	out := make([]int32, 0, len(in))
	for _, v := range in {
		out = append(out, int32(v))
	}
	return out
}

func designBenchToPb(in []entity.DesignBenchSlot) []*pb_common.DesignBenchSlot {
	out := make([]*pb_common.DesignBenchSlot, 0, len(in))
	for _, s := range in {
		out = append(out, designSlotToPb(s))
	}
	return out
}

func designSlotToPb(s entity.DesignBenchSlot) *pb_common.DesignBenchSlot {
	out := &pb_common.DesignBenchSlot{
		Id:      int32(s.Id),
		ViewKey: s.ViewKey,
		// ВТОРАЯ ОСЬ ВЕРСТАКА (0349). Пустое в базе читается как flat — одним и тем же правилом
		// на всех трёх ярусах, иначе строка старого писателя и строка нового попали бы в РАЗНЫЕ
		// слоты одного адреса.
		Kind:       entity.DesignKindOrFlat(s.Kind),
		DetailName: s.DetailName.String,
		PictureId:  int32(s.PictureId.Int32),
		SlotRev:    int32(s.SlotRev),
		SetBy:      s.SetBy,
	}
	// ЧЕЙ ВЕРСТАК (0356): 0 = безколорвейный (флэтовый либо легаси-рендер), одно правило NULL→0
	// на всех ярусах.
	out.ColorwayId = int32(entity.DesignColorwayOrNone(s.ColorwayId))
	if s.SetAt.Valid {
		out.SetAt = timestamppb.New(s.SetAt.Time)
	}
	if s.Picture != nil {
		out.Picture = designPictureToPb(*s.Picture)
		// ШТАМП ПРОГОНА ПЛИТЫ ЕДЕТ ТОЛЬКО ВМЕСТЕ С ПЛИТОЙ, и это не оптимизация: пустой слот не
		// имеет прогона ни в каком смысле, и ненулевой rrev рядом с пустой стороной читался бы как
		// «здесь что-то стояло», то есть как факт, которого никто не утверждал.
		out.RunKind = s.RunKind
		out.RunRrev = int32(s.RunRrev)
	}
	// STALE FLAT DETAIL AND ITS «KEEP» (0400) — computed by the store over the whole bench.
	out.Stale = s.Stale
	out.Kept = s.Kept
	out.MadeByModel = s.MadeByModel
	out.StaleAgainstRunId = int32(s.StaleAgainstRunId)
	if s.Kept {
		out.KeptBy = s.KeptBy
		if s.KeptAt.Valid {
			out.KeptAt = timestamppb.New(s.KeptAt.Time)
		}
	}
	return out
}

func designPicturesToPb(in []entity.DesignPicture) []*pb_common.DesignPicture {
	out := make([]*pb_common.DesignPicture, 0, len(in))
	for _, p := range in {
		out = append(out, designPictureToPb(p))
	}
	return out
}

func designPictureToPb(p entity.DesignPicture) *pb_common.DesignPicture {
	out := &pb_common.DesignPicture{
		Id:          int32(p.Id),
		TechCardId:  int32(p.TechCardId),
		RunId:       p.RunId.Int32,
		BatchId:     p.BatchId.Int32,
		Ordinal:     int32(p.Ordinal),
		Kind:        p.Kind,
		GhostView:   p.GhostView.String,
		DerivedFrom: p.DerivedFrom.Int32,
		// КАКИМ ГЛАГОЛОМ кадр отделился от родителя (0359, J-1): crop | flatten | пусто. Пустое
		// читается ТОЛЬКО в паре с DerivedFrom — корень против неклассифицированной легаси-строки.
		// `layer_rev` рядом дискриминатором НЕ является и никогда не был: кроп наследует его у
		// родителя, поэтому кроп ОТРЕДАКТИРОВАННОГО листа приходит с той же ненулевой ревизией,
		// что и флэттен.
		Derivation:  p.Derivation,
		SourceClass: p.SourceClass,
		MixedInput:  p.MixedInput,
		LayerRev:    int32(p.LayerRev),
		HiddenBy:    p.HiddenBy.String,
		// W-12: «выбран» — НЕ обратная сторона hidden. Спрятать значит убрать с глаз, выбрать —
		// поднять над остальными, и выбранных может быть несколько.
		Selected: p.Selected,
		// ЧЕЙ КАДР (0356): 0 на флэте = «оси нет по существу», 0 на рендере/3D = «не
		// атрибутирован» (до оси либо колорвей удалён); различает их пара с Kind.
		ColorwayId: int32(entity.DesignColorwayOrNone(p.ColorwayId)),
		// ТОЛЬКО ДЛЯ ПОКАЗА (0361, D-24): виден в артефактах, не вход ни одного прогона.
		DisplayOnly: p.DisplayOnly,
		// ПРАВКА, ЗАНЯВШАЯ МЕСТО КАДРА (0369, O-53): 0 = не заменён, NULL колонки читается нулём.
		// Ноль уходит на провод ЯВНЫМ ключом (гейтвей эмитит незаполненные поля), и клиент отличает
		// его от ОТСУТСТВИЯ ключа — так выглядит сервер старше поля, который заменять не умеет.
		ReplacedBy: p.ReplacedBy.Int32,
		CreatedAt:  timestamppb.New(p.CreatedAt),
		// T28 v2: углы undo/redo по всей цепочке (стор, annotateEditChains).
		CanUndo:  p.CanUndo,
		CanRedo:  p.CanRedo,
		UndoToId: int32(p.UndoToId),
	}
	if p.UndoneAt.Valid {
		out.UndoneAt = timestamppb.New(p.UndoneAt.Time)
	}
	// 0397: the worker's pixel labels («grey»).
	for _, f := range strings.Split(p.QAFlags, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out.Flags = append(out.Flags, f)
		}
	}
	if p.HiddenAt.Valid {
		out.HiddenAt = timestamppb.New(p.HiddenAt.Time)
	}
	if len(p.CompositeViews) > 0 {
		var views []string
		if err := json.Unmarshal(p.CompositeViews, &views); err == nil {
			out.CompositeViews = views
		}
	}
	out.Media = designMediaToPb(p.Media)
	return out
}

// designCardOutputsToPb converts the card's whole-card generative outputs.
//
// ШТАМП ЕДЕТ РЯДОМ С КАРТИНКОЙ, А НЕ ВЫВОДИТСЯ ИЗ НЕЁ. Прогон такого кадра почти всегда лежит вне
// страницы истории в этом же ответе, и три факта из картинки не восстановить: род ПРОГОНА (перекрас
// рождает кадры рода `render`, и без штампа результат ON MODEL считался бы рендером), ревизию и
// колорвей прогона. Клиент, синтезирующий прогон из штампа, получает ровно ту форму `{picture, run}`,
// которую читают все разделы.
//
// BatchId берётся У КАРТИНКИ, а не второй колонкой сущности: это один и тот же факт, и вторая копия
// была бы вторым источником правды.
func designCardOutputsToPb(in []entity.DesignCardOutput) []*pb_common.DesignCardOutput {
	out := make([]*pb_common.DesignCardOutput, 0, len(in))
	for _, o := range in {
		out = append(out, &pb_common.DesignCardOutput{
			Picture:       designPictureToPb(o.Picture),
			RunId:         int32(o.RunId),
			RunKind:       o.RunKind,
			RunRrev:       int32(o.RunRrev),
			RunColorwayId: int32(o.RunColorwayId),
			BatchId:       o.Picture.BatchId.Int32,
			RunWorkflow:   o.RunWorkflow,
		})
	}
	return out
}

// designMediaToPb converts a media row and fills the content hash the shared converter does not
// carry yet. The hash is what earns a plate its «stale» badge — the client compares it against the
// hash frozen in the run's input snapshot — so a picture served without it cannot be told fresh
// from re-flattened.
func designMediaToPb(m *entity.MediaFull) *pb_common.MediaFull {
	if m == nil {
		return nil
	}
	out := dto.ConvertEntityToCommonMedia(m)
	if out != nil && m.ContentHash.Valid {
		out.ContentHash = m.ContentHash.String
	}
	return out
}

func designBatchesToPb(in []entity.DesignBatch) []*pb_common.DesignBatch {
	out := make([]*pb_common.DesignBatch, 0, len(in))
	for _, b := range in {
		out = append(out, designBatchToPb(b))
	}
	return out
}

func designBatchToPb(b entity.DesignBatch) *pb_common.DesignBatch {
	return &pb_common.DesignBatch{
		Id:              int32(b.Id),
		TechCardId:      int32(b.TechCardId),
		ClientRequestId: b.ClientRequestId,
		Author:          b.Author,
		FilesCount:      int32(b.FilesCount),
		SizeBytes:       b.SizeBytes,
		CreatedAt:       timestamppb.New(b.CreatedAt),
		Pictures:        designPicturesToPb(b.Pictures),
	}
}

// joinDesignRunInputMedia resolves the pictures a frozen snapshot only REMEMBERS BY ID (S-11).
//
// ЧТО БЫЛО СЛОМАНО. `DesignInputRef.media` и `DesignInputSlot.media` объявлены в контракте как
// «joined from media_id at read time», и этот join НЕ БЫЛ НАПИСАН НИГДЕ. Снимок пишется один раз
// при старте и хранит только `media_id` — это правильно и записано отдельным доводом («IDS ARE
// STORED, MediaFull IS SERVED»): картинку нельзя морозить, её могли переименовать, пережать или
// удалить. Но читающая половина обещания отсутствовала, и потому `media` не был заполнен НИ У
// ОДНОГО прогона НИ ДЛЯ КОГО. Владелец видел это как «в деталке прогона у референсов всегда
// no image» — и был прав буквально: сервер честно слал пустоту.
//
// ⚠ ФЛАГ `deleted` СТАВИТСЯ ЗДЕСЬ, И РАНЬШЕ ОН НЕ СТАВИЛСЯ НИКОГДА. Он значит «строки медиа
// больше нет», и узнать это можно ровно в момент чтения: на старте она была. Отсутствие join'а
// делало «deleted» полем, которое не могло стать истинным, — то есть «какой вход исчез» было
// неотвечаемым вопросом, хотя контракт обещает ответ.
//
// ОДИН ЗАПРОС НА ВЕСЬ ОТВЕТ, А НЕ НА СТРОКУ. История отдаётся страницами по десятки прогонов, у
// каждого до дюжины входов; join по одному дал бы сотни обращений на один экран. Идентификаторы
// собираются со всех строк разом и резолвятся одним `GetMediaByIds`.
func (s *Server) joinDesignRunInputMedia(ctx context.Context, runs []*pb_common.DesignRun) {
	seen := make(map[int]struct{})
	for _, r := range runs {
		in := r.GetInputs()
		if in == nil {
			continue
		}
		for _, ref := range in.GetRefs() {
			if id := int(ref.GetMediaId()); id > 0 {
				seen[id] = struct{}{}
			}
		}
		for _, sl := range in.GetSlots() {
			if id := int(sl.GetMediaId()); id > 0 {
				seen[id] = struct{}{}
			}
		}
	}
	if len(seen) == 0 {
		return
	}
	ids := make([]int, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	found, err := s.repo.Media().GetMediaByIds(ctx, ids)
	if err != nil {
		// ОТКАЗ JOIN'А НЕ ОТМЕНЯЕТ ОТВЕТ. В строке истории кроме картинок есть идентификаторы,
		// слова, попытки и деньги — всё это правда и без него. Уронить весь запрос значило бы
		// спрятать прогон целиком из-за неудавшегося украшения; а ставить `deleted` по ошибке
		// чтения — солгать, что вход удалён, когда он, возможно, жив.
		slog.Default().ErrorContext(ctx, "design: failed to join input media into run snapshots",
			slog.String("err", err.Error()))
		return
	}
	fill := func(id int32) (*pb_common.MediaFull, bool) {
		if id <= 0 {
			return nil, false
		}
		m, ok := found[int(id)]
		if !ok {
			return nil, true
		}
		return designMediaToPb(&m), false
	}
	for _, r := range runs {
		in := r.GetInputs()
		if in == nil {
			continue
		}
		for _, ref := range in.GetRefs() {
			ref.Media, ref.Deleted = fill(ref.GetMediaId())
		}
		for _, sl := range in.GetSlots() {
			sl.Media, sl.Deleted = fill(sl.GetMediaId())
		}
	}
}

// joinDesignLayerRasterMedia resolves the PIXELS a layer only remembers by id (0355, X-2).
//
// ЧТО БЫЛО СЛОМАНО. Пиксельный канал слоя хранится как `raster_media_id`, и это правильно — по тем
// же доводам, по которым снимок прогона хранит идентификаторы, а не картинки. Но читающая половина
// обещания отсутствовала: `raster_media_id` уезжал на провод ГОЛЫМ ЧИСЛОМ, а глагола «прочитай
// медиа по id» в этом контракте нет вовсе. Клиент, получивший число и ничего больше, имеет ровно
// два хода, и оба плохие: запереть пиксельные инструменты (и тогда «покрасил → сохранил → открыл
// заново» не круг, а тупик) или завести холст КОПИЕЙ ПОДЛОЖКИ — а первое же сохранение записало бы
// эту копию поверх вчерашней живописи, молча и безвозвратно, потому что ленты правок у слоя нет.
//
// ТОТ ЖЕ ПРИЁМ, ЧТО У joinDesignRunInputMedia, А НЕ ВТОРОЙ. Живое медиа доезжает картинкой,
// исчезнувшее ПОМЕЧАЕТСЯ удалённым, запрос ОДИН на весь ответ. Соединение батчевое, хотя редактор
// читает один слой: построчный вариант пришлось бы переписывать в тот день, когда список слоёв
// понадобится с пикселями, и в репозитории появились бы два соединения одного факта.
//
// ⚠ ОТКАЗ ЗАПРОСА — ЭТО «МЫ НЕ ЗНАЕМ», А НЕ «ЕГО НЕТ». Ни `raster_deleted`, ни ошибка всего вызова:
// первое солгало бы про пропажу файла, который, вероятно, жив, второе спрятало бы слой, у которого
// кроме пикселей есть ШТРИХИ и ревизия, — а именно за ними редактор сюда и пришёл.
func (s *Server) joinDesignLayerRasterMedia(ctx context.Context, layers []*pb_common.DesignEditLayer) {
	seen := make(map[int]struct{})
	for _, l := range layers {
		// 0 — «никогда не красили», а не «медиа пропало»: такой слой не участвует в запросе и не
		// получает флаг. Спутать эти два состояния значит отправить человека искать живопись,
		// которой не было.
		if id := int(l.GetRasterMediaId()); id > 0 {
			seen[id] = struct{}{}
		}
	}
	if len(seen) == 0 {
		return
	}
	ids := make([]int, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	found, err := s.repo.Media().GetMediaByIds(ctx, ids)
	if err != nil {
		slog.Default().ErrorContext(ctx, "design: failed to join the raster media into edit layers",
			slog.String("err", err.Error()))
		return
	}
	for _, l := range layers {
		id := int(l.GetRasterMediaId())
		if id <= 0 {
			continue
		}
		m, ok := found[id]
		if !ok {
			l.RasterMedia, l.RasterDeleted = nil, true
			continue
		}
		l.RasterMedia, l.RasterDeleted = designMediaToPb(&m), false
	}
}

func designRunsToPb(ctx context.Context, in []entity.DesignRun) []*pb_common.DesignRun {
	out := make([]*pb_common.DesignRun, 0, len(in))
	for _, r := range in {
		out = append(out, designRunToPb(ctx, r))
	}
	return out
}

func designRunToPb(ctx context.Context, r entity.DesignRun) *pb_common.DesignRun {
	out := &pb_common.DesignRun{
		Id:              int32(r.Id),
		TechCardId:      int32(r.TechCardId),
		Kind:            r.Kind,
		Status:          r.Status,
		ClientRequestId: r.ClientRequestId,
		ProfileName:     r.ProfileName,
		// profile_version is an INT column and a STRING field on the wire — the contract keeps it
		// open so a profile may one day be versioned as «v4.1» rather than «4». Formatting here is
		// the whole adaptation; the column stays numeric until the contract's freedom is used.
		ProfileVersion:   strconv.Itoa(r.ProfileVersion),
		Ask:              r.Ask.String,
		FitAtLaunch:      r.FitAtLaunch.String,
		Rrev:             int32(r.Rrev),
		RequestedOutputs: int32(r.RequestedOutputs),
		Currency:         r.Currency,
		Author:           r.Author,
		ArchivedBy:       r.ArchivedBy.String,
		ErrorCode:        r.ErrorCode.String,
		LastError:        r.LastError.String,
		OutputText:       r.OutputText.String,
		// Отправленный текст промпта (0352). Пустая строка = воркер прогон ещё не поднимал; это
		// честный ответ, а не потеря — до диспатча отправленного текста не существует.
		Prompt: r.Prompt.String,
		// РОДОСЛОВНАЯ РЕРАНА (0348). Без неё история не отличает «повторили прогон 12» от
		// «сделали похожий», а именно это отличие делает реран читаемым из одной строки.
		RerunOf: r.RerunOf.Int32,
		// ДЛЯ КАКОГО КОЛОРВЕЯ прогон (0356): 0 = род без оси, прогон до оси либо колорвей
		// удалён (замороженные params при этом помнят просимый id).
		ColorwayId: int32(entity.DesignColorwayOrNone(r.ColorwayId)),
		CreatedAt:  timestamppb.New(r.CreatedAt),
		Pictures:   designPicturesToPb(r.Pictures),
	}
	if r.CancelRequestedAt.Valid {
		out.CancelRequestedAt = timestamppb.New(r.CancelRequestedAt.Time)
	}
	if r.ArchivedAt.Valid {
		out.ArchivedAt = timestamppb.New(r.ArchivedAt.Time)
	}
	if r.StartedAt.Valid {
		out.StartedAt = timestamppb.New(r.StartedAt.Time)
	}
	if r.CompletedAt.Valid {
		out.CompletedAt = timestamppb.New(r.CompletedAt.Time)
	}
	if r.PriceEstimate.Valid {
		out.PriceEstimate = &pb_decimal.Decimal{Value: r.PriceEstimate.Decimal.String()}
	}
	if r.PriceActual.Valid {
		out.PriceActual = &pb_decimal.Decimal{Value: r.PriceActual.Decimal.String()}
	}
	if len(r.Params) > 0 {
		p := &pb_common.DesignRunParams{}
		if err := designUnmarshalJSON(r.Params, p); err == nil {
			out.Params = p
		} else {
			slog.Default().WarnContext(ctx, "design run params did not parse",
				slog.Int("run_id", r.Id), slog.String("err", err.Error()))
		}
	}
	if len(r.Inputs) > 0 {
		in := &pb_common.DesignInputSnapshot{}
		if err := designUnmarshalJSON(r.Inputs, in); err == nil {
			out.Inputs = in
		} else {
			slog.Default().WarnContext(ctx, "design run inputs did not parse",
				slog.Int("run_id", r.Id), slog.String("err", err.Error()))
		}
	}
	for _, a := range r.Attempts {
		att := &pb_common.DesignRunAttempt{
			AttemptNo:         int32(a.AttemptNo),
			Provider:          a.Provider,
			ProviderRequestId: a.ProviderRequestId.String,
			// The provider idempotency key is stored ONCE, on the run, and repeated on every
			// attempt here so a reader holding one attempt can reconcile against the provider's
			// billing without loading the run. Two homes for one key is how a retry ends up buying
			// a second picture, so the attempt table has no column of its own.
			ProviderIdempotencyKey: r.ProviderIdempotencyKey,
			State:                  a.State,
			StartedAt:              timestamppb.New(a.StartedAt),
			ErrorCode:              a.ErrorCode.String,
		}
		if a.FinishedAt.Valid {
			att.FinishedAt = timestamppb.New(a.FinishedAt.Time)
		}
		if a.Price.Valid {
			att.Price = &pb_decimal.Decimal{Value: a.Price.Decimal.String()}
		}
		out.Attempts = append(out.Attempts, att)
	}
	return out
}

func designReferencesToPb(in []entity.DesignReference) []*pb_common.DesignReference {
	out := make([]*pb_common.DesignReference, 0, len(in))
	for _, r := range in {
		out = append(out, designReferenceToPb(r))
	}
	return out
}

func designReferenceToPb(r entity.DesignReference) *pb_common.DesignReference {
	out := &pb_common.DesignReference{
		TechCardId: int32(r.TechCardId),
		MediaId:    int32(r.MediaId),
		Role:       r.Role,
		// The human's words about THIS reference (W-3). Without them a board of eight references
		// states eight roles and no intent, and the intent is the half that changes the answer.
		Note: r.Note.String,
		// WHICH DETAIL this reference is about (0360, J-9), 0 = none stated. A pointer rather than
		// a copy of the name — the client resolves the word from the card's bench by this id, so a
		// rename stays one fact instead of two that drift.
		DetailSlotId: r.DetailSlotId.Int32,
		Ordinal:      int32(r.Ordinal),
		SetBy:        r.SetBy,
		SetAt:        timestamppb.New(r.SetAt),
		// The board label (101): who set it, its state, the model's purpose proposal and what it read
		// (never sent to a prompt — the client shows it greyed in «what the model gets» only).
		LabelSource:     r.LabelSource,
		LabelState:      entity.DesignLabelStateOrOk(r.LabelState),
		ProposedPurpose: r.ProposedPurpose,
		ModelCaption:    r.ModelCaption.String,
		LabelModel:      r.LabelModel,
	}
	if r.LabelledAt.Valid {
		out.LabelledAt = timestamppb.New(r.LabelledAt.Time)
	}
	return out
}

func designLayersToPb(in []entity.DesignEditLayer, withStrokes bool) []*pb_common.DesignEditLayer {
	out := make([]*pb_common.DesignEditLayer, 0, len(in))
	for _, l := range in {
		out = append(out, designLayerToPb(l, withStrokes))
	}
	return out
}

func designLayerToPb(l entity.DesignEditLayer, withStrokes bool) *pb_common.DesignEditLayer {
	out := &pb_common.DesignEditLayer{
		Id:          int32(l.Id),
		TechCardId:  int32(l.TechCardId),
		BaseMediaId: l.BaseMediaId.Int32,
		Rev:         int32(l.Rev),
		// PROVENANCE (0350). `origin` is served NORMALISED — an empty column reads as `drawn`,
		// which is what every layer that predates the field is — so a client never has to know
		// that the default was written by a migration rather than by a writer.
		Origin:          entity.DesignLayerOriginOrDrawn(l.Origin),
		SourceMediaId:   l.SourceMediaId.Int32,
		SourcePictureId: l.SourcePictureId.Int32,
		// THE PIXEL CHANNEL (0355) IS SERVED EVERYWHERE, INCLUDING THE LIST, and that is not an
		// inconsistency with `strokes` being held back: strokes are up to 512 KB per layer, this is
		// a bare id. A band that omitted it could not tell a painted canvas from an empty one.
		RasterMediaId: l.RasterMediaId.Int32,
		UpdatedBy:     l.UpdatedBy,
		UpdatedAt:     timestamppb.New(l.UpdatedAt),
	}
	if withStrokes {
		out.Strokes = l.Strokes
	}
	return out
}

func designBudgetToPb(b entity.DesignBudget) *pb_common.DesignBudget {
	return &pb_common.DesignBudget{
		Day:      b.Day,
		Spent:    &pb_decimal.Decimal{Value: b.Spent.String()},
		Reserved: &pb_decimal.Decimal{Value: b.Reserved.String()},
		Currency: b.Currency,
		Timezone: b.Timezone,
	}
}

// designColourRecipesToPb turns the raw recipe objects the store carried through into the wire's
// shape. A recipe that does not parse is DROPPED rather than shipped half-built: a chip restores a
// recipe, and half a recipe restores the wrong colour.
func designColourRecipesToPb(ctx context.Context, in []json.RawMessage) []*pb_common.DesignColourRecipe {
	out := make([]*pb_common.DesignColourRecipe, 0, len(in))
	for _, raw := range in {
		r := &pb_common.DesignColourRecipe{}
		if err := designUnmarshalJSON(raw, r); err != nil {
			slog.Default().WarnContext(ctx, "a design colour recipe did not parse",
				slog.String("err", err.Error()))
			continue
		}
		out = append(out, r)
	}
	return out
}

// designUnmarshalJSON reads a stored JSON column into a protobuf message.
//
// DiscardUnknown is TRUE here and that is deliberate: the columns hold snapshots written by an
// older binary, and a field that has since been renamed must not make a whole history row
// unreadable. It is the opposite decision from the gateway's request parsing, where an unknown
// field means the client is confused and must be told.
var designJSONUnmarshal = protojson.UnmarshalOptions{DiscardUnknown: true}

// Принимает []byte, а не json.RawMessage: JSON-колонки полосы приезжают из стора как
// entity.RawJSON (NULL-безопасный сырой JSON), и оба типа суть []byte.
func designUnmarshalJSON(raw []byte, into proto.Message) error {
	return designJSONUnmarshal.Unmarshal(raw, into)
}

// intMapToPb is the shape the wire wants that Go does not carry.
func intMapToPb(in map[int]int) map[int32]int32 {
	out := make(map[int32]int32, len(in))
	for k, v := range in {
		out[int32(k)] = int32(v)
	}
	return out
}

// intMapStringToPb — the same for a string-keyed count (OutputsTotalByWorkflow).
func intMapStringToPb(in map[string]int) map[string]int32 {
	out := make(map[string]int32, len(in))
	for k, v := range in {
		out[k] = int32(v)
	}
	return out
}
