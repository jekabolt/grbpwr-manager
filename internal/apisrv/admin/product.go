package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/apisrv/apierr"
	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/cache"
	"github.com/jekabolt/grbpwr-manager/internal/dto"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/saferun"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	pb_common "github.com/jekabolt/grbpwr-manager/proto/gen/common"
	"github.com/shopspring/decimal"
	"golang.org/x/exp/slices"
	pb_decimal "google.golang.org/genproto/googleapis/type/decimal"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// CreateColorway creates a new DRAFT colourway attached to an existing style (R2/R4 write
// decomposition, replacing the coupled UpsertColorway). It writes only colourway-owned data — no style
// facts (UpdateStyle), no variants (CreateVariant), no size chart (UpdateStyleSizeChart). The colourway
// starts DRAFT and goes live through PublishColorway.
func (s *Server) CreateColorway(ctx context.Context, req *pb_admin.CreateColorwayRequest) (*pb_admin.CreateColorwayResponse, error) {
	if err := rejectEmbeddedColorwayUsages(req.GetDevelopment()); err != nil {
		return nil, err
	}
	if _, write := s.costingAccess(ctx); !write && costPriceProvided(req.GetCostPrice()) {
		return nil, status.Error(codes.PermissionDenied, "costing:write is required to set a colourway cost_price")
	}
	id, err := s.createColorway(ctx, colorwayCreateInput{
		StyleID:                   int(req.GetStyleId()),
		Merchandising:             req.GetMerchandising(),
		CountryCode:               req.GetCountryCode(),
		ThumbnailMediaID:          req.GetThumbnailMediaId(),
		SecondaryThumbnailMediaID: req.GetSecondaryThumbnailMediaId(),
		Translations:              req.GetTranslations(),
		CostPrice:                 req.GetCostPrice(),
		MediaIDs:                  req.GetMediaIds(),
		Tags:                      req.GetTags(),
		Prices:                    req.GetPrices(),
		Development:               req.GetDevelopment(),
	})
	if err != nil {
		return nil, createColorwayStatus(ctx, err)
	}
	return &pb_admin.CreateColorwayResponse{ColorwayId: int32(id)}, nil
}

// colorwayCreateInput is a CreateColorway request with the request type taken off it — the same
// fields, so that a caller which is not an RPC (the «create colourways from archive» action, Ф6.2)
// can travel the identical road instead of assembling its own convoy of converter calls.
//
// It carries the WIRE types rather than entity ones deliberately: dto.BuildColorwayInsertEntity is
// where a colourway's form is decided (the three-uppercase colour code, its presence in the colour
// dictionary, the hex override's shape, the rounding of a cost), and a second caller building
// entity.ColorwayInsert by hand would be a second opinion about what a colourway is — the kind that
// agrees today and drifts on the next rule.
type colorwayCreateInput struct {
	StyleID                   int
	Merchandising             *pb_common.ColorwayMerchandisingInsert
	CountryCode               string
	ThumbnailMediaID          int32
	SecondaryThumbnailMediaID int32
	Translations              []*pb_common.ColorwayInsertTranslation
	CostPrice                 *pb_decimal.Decimal
	MediaIDs                  []int32
	Tags                      []*pb_common.ColorwayTagInsert
	Prices                    []*pb_common.ColorwayPriceInsert
	Development               *pb_common.ColorwayDevelopmentInsert
	// DevelopmentFields narrows Development to the leaves it names (update_mask semantics); nil =
	// every leaf the block carries, which is what an RPC create means. The archive press names its
	// three (name, colours, name_i18n) so the lab-dip half of the block is not written as «empty».
	DevelopmentFields *fieldmaskpb.FieldMask
	// RestoreSkuColorToken is the archive press's TRUSTED restore of the token the colourway had on
	// its source base — see entity.ColorwayInsert.RestoreSkuColorToken. Not on the wire: the
	// CreateColorway RPC never sets it, and a request naming merchandising.sku_color_token is refused
	// below, so this is the only door a chosen token comes through.
	RestoreSkuColorToken string
}

// errColorwayInvalid marks the converter's refusal — a colour code that is not three uppercase
// characters, one the colour dictionary does not carry, a malformed hex override. It is a sentinel
// rather than a status because the second caller has to TELL IT APART from the store's refusals: an
// archive full of colours reports the bad one and carries on with the rest, and it can only do that
// if the errors still answer errors.Is.
var errColorwayInvalid = errors.New("invalid colourway")

// createColorway is the ONE way a draft colourway comes into being on this server: convert, write,
// and run the side effects a new colourway has (hero cache, dictionary counts, storefront
// revalidation).
//
// It returns errors RAW — errColorwayInvalid, or whatever the store said (entity.ErrColorwayColorExists,
// entity.ErrTechCardReleased, entity.ErrColorwayNotSellable, sql.ErrNoRows) — because a gRPC status
// does not wrap and every caller past the first has to classify. createColorwayStatus below is what
// turns one into the answer an RPC gives.
//
// The CAPABILITY gates are NOT here and must not move here: rejectEmbeddedColorwayUsages and the
// costing:write check answer questions about the REQUEST and about who sent it, and a caller that
// has no request and no cost to set would be asking them of nobody.
//
// T45 (owner's decisions 1 and 4): the SKU colour token is the server's to mint, so a request that
// names one is refused (field violation merchandising.sku_color_token). The dictionary family is
// never a reason to refuse (dictionaries rework): an empty or unknown one is proposed from the main
// colour's hex, else filed under UNK (dto.ResolveColorwayFamily); the one colour fact required is a
// name — a colourway with no name, no family and no hex is refused on development.name. Both
// refusals are *entity.ValidationError, which createColorwayStatus turns into InvalidArgument.
func (s *Server) createColorway(ctx context.Context, in colorwayCreateInput) (int, error) {
	// The family is resolved here against the cached dictionary, so the cache must be current first:
	// a family created a moment ago on another instance would otherwise read as «not a family» and be
	// silently replaced (nearest / UNK). The store's own check comes after the resolution.
	if _, err := cache.EnsureDictionaryFresh(ctx, s.repo.Dictionary(), s.repo.Cache()); err != nil {
		return 0, fmt.Errorf("can't refresh dictionary before colourway create: %w", err)
	}
	prd, err := dto.BuildColorwayInsertEntity(in.Merchandising, in.CountryCode, in.ThumbnailMediaID,
		in.SecondaryThumbnailMediaID, in.Translations, in.CostPrice, cache.ColorDictFor(ctx))
	if err != nil {
		return 0, fmt.Errorf("%w: %v", errColorwayInvalid, err)
	}
	if token := prd.ProductBodyInsert.SkuColorToken; token != "" {
		return 0, entity.NewFieldViolation("merchandising.sku_color_token", "server_minted", token,
			"leave it empty: the server mints the SKU colour token when the colourway is created, and it never changes")
	}
	dev, err := dto.ColorwayDevelopmentPatchFromPb(in.Development, in.DevelopmentFields)
	if err != nil {
		return 0, err
	}
	// A palette colourway carries its own name (owner's decision 3) — the store refuses it too, this
	// just answers before the dictionary and the family are consulted.
	if dev.MainColour() != nil {
		name := ""
		if dev.Name != nil {
			name = *dev.Name
		}
		if ve := entity.CheckColorwayPaletteName(true, name, true); ve != nil {
			return 0, ve
		}
	}
	if err := dto.ResolveColorwayFamily(prd, dto.ColorwayMainHex(dev), dev.OwnName(), true, cache.ColorDictFor(ctx)); err != nil {
		return 0, err
	}
	prd.RestoreSkuColorToken = in.RestoreSkuColorToken
	id, err := s.repo.Products().CreateColorway(ctx, in.StyleID, prd,
		dto.ConvertColorwayMediaIDs(in.MediaIDs), dto.ConvertColorwayTags(in.Tags), dto.ConvertColorwayPrices(in.Prices),
		stampColorwayDevelopmentActor(ctx, dev))
	if err != nil {
		return 0, err
	}
	s.afterColorwayWrite(ctx, id)
	return id, nil
}

// createColorwayStatus is the answer an RPC gives for what createColorway returned.
func createColorwayStatus(ctx context.Context, err error) error {
	if errors.Is(err, errColorwayInvalid) {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	return colorwayWriteError(ctx, "create", 0, err)
}

// UpdateColorway patches a colourway's own merchandising fields under an optimistic lock (R2/R4). It
// never touches style facts, variants, stock or the size chart.
//
// T45: an update_mask whose every path is under `development` (the lab-dip panel, the palette
// editor, a name translation) writes the development block ALONE — merchandising is then neither
// required nor read, and the store leaves the merch row, translations, media, tags and prices as
// they are. Any other mask keeps the merchandising row a full replace, where an empty (or unknown)
// family (merchandising.color_code) keeps the stored one, unless this request changes the main hex
// (palette or dev_hex) — then the store files it under the family nearest to the new hex. The SKU colour token is an
// echo guard only (the store refuses a changed one).
//
// Labels rework D-02: an update_mask of exactly `country_code` writes the country of origin ALONE
// (updateColorwayCountry); every other mask is unchanged.
func (s *Server) UpdateColorway(ctx context.Context, req *pb_admin.UpdateColorwayRequest) (*pb_admin.UpdateColorwayResponse, error) {
	if err := rejectEmbeddedColorwayUsages(req.GetDevelopment()); err != nil {
		return nil, err
	}
	if _, write := s.costingAccess(ctx); !write && costPriceProvided(req.GetCostPrice()) {
		return nil, status.Error(codes.PermissionDenied, "costing:write is required to set a colourway cost_price")
	}
	// A family the client names is validated against the cached dictionary below, before the store's
	// own freshness check: refresh first, or a family created a moment ago on another instance is
	// read as «not a family» and dropped.
	if _, err := cache.EnsureDictionaryFresh(ctx, s.repo.Dictionary(), s.repo.Cache()); err != nil {
		return nil, status.Error(codes.Internal, fmt.Sprintf("can't refresh dictionary before colourway update: %v", err))
	}
	if dto.UpdateMaskIsCountryOnly(req.GetUpdateMask()) {
		return s.updateColorwayCountry(ctx, req)
	}
	dev, err := dto.ColorwayDevelopmentPatchFromPb(req.GetDevelopment(), req.GetUpdateMask())
	if err != nil {
		return nil, colorwayRequestError(err)
	}
	var prd *entity.ColorwayInsert // nil = a development-only write
	if !dto.UpdateMaskIsDevelopmentOnly(req.GetUpdateMask()) {
		// Translations/media/tags/prices are a sparse update in the store (empty slice = leave unchanged).
		prd, err = dto.BuildColorwayInsertEntity(req.GetMerchandising(), req.GetCountryCode(), req.GetThumbnailMediaId(), req.GetSecondaryThumbnailMediaId(), req.GetTranslations(), req.GetCostPrice(), cache.ColorDictFor(ctx))
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("invalid colourway: %v", err))
		}
		// Update: only the own name is settled here; an unnamed family is the store's to decide
		// (it alone knows the stored family and main hex — storedFamilyOnUpdate).
		if err := dto.ResolveColorwayFamily(prd, "", dev.OwnName(), false, cache.ColorDictFor(ctx)); err != nil {
			return nil, colorwayRequestError(err)
		}
	}
	lockVersion, err := s.repo.Products().UpdateColorway(ctx, int(req.GetColorwayId()), int(req.GetExpectedColorwayVersion()), prd,
		dto.ConvertColorwayMediaIDs(req.GetMediaIds()), dto.ConvertColorwayTags(req.GetTags()), dto.ConvertColorwayPrices(req.GetPrices()),
		stampColorwayDevelopmentActor(ctx, dev))
	if err != nil {
		return nil, colorwayWriteError(ctx, "update", int(req.GetColorwayId()), err)
	}
	s.afterColorwayWrite(ctx, int(req.GetColorwayId()))
	return &pb_admin.UpdateColorwayResponse{LockVersion: int32(lockVersion)}, nil
}

// updateColorwayCountry is UpdateColorway for an update_mask of exactly `country_code` (labels rework
// D-02): the tech card's composition label sets a missing country of origin in place. Only the
// country is written — merchandising, media, tags, prices, translations and the development block in
// the request are ignored — under the same shared lock (expected_colorway_version), and the same
// after-write refresh runs (storefront revalidation). An empty code is refused here; an unknown one by
// the store, both as a field violation on country_code.
func (s *Server) updateColorwayCountry(ctx context.Context, req *pb_admin.UpdateColorwayRequest) (*pb_admin.UpdateColorwayResponse, error) {
	code := strings.ToUpper(strings.TrimSpace(req.GetCountryCode()))
	if code == "" {
		return nil, apierr.Invalid(entity.NewFieldViolation("country_code", "required", "",
			"update_mask names only country_code, so country_code must carry an ISO 3166-1 alpha-2 code"))
	}
	lockVersion, err := s.repo.Products().UpdateColorwayCountry(ctx, int(req.GetColorwayId()), int(req.GetExpectedColorwayVersion()), code)
	if err != nil {
		return nil, colorwayWriteError(ctx, "update", int(req.GetColorwayId()), err)
	}
	s.afterColorwayWrite(ctx, int(req.GetColorwayId()))
	return &pb_admin.UpdateColorwayResponse{LockVersion: int32(lockVersion)}, nil
}

// stampColorwayDevelopmentActor threads the authenticated admin identity into the store-owned
// lab-dip audit path. The actor has no wire representation on the writable patch, so a request
// cannot substitute another username.
func stampColorwayDevelopmentActor(ctx context.Context, patch *entity.ColorwayDevelopmentPatch) *entity.ColorwayDevelopmentPatch {
	if patch != nil {
		patch.Actor = authsrv.GetAdminUsername(ctx)
	}
	return patch
}

// colorwayRequestError answers a refusal of the REQUEST's own shape found before the store is
// reached (a palette, a translation, a family). They are field-tagged *entity.ValidationError;
// anything else is still the caller's input, so InvalidArgument either way.
func colorwayRequestError(err error) error {
	var ve *entity.ValidationError
	if errors.As(err, &ve) {
		return apierr.Invalid(ve)
	}
	return status.Error(codes.InvalidArgument, err.Error())
}

func rejectEmbeddedColorwayUsages(dev *pb_common.ColorwayDevelopmentInsert) error {
	if len(dev.GetUsages()) == 0 {
		return nil
	}
	return apierr.Invalid(entity.NewFieldViolation("development.usages",
		"the recipe is written via UpdateColorwayRecipe", "",
		"remove development.usages from this request and call UpdateColorwayRecipe separately"))
}

// UpdateColorwayRecipe replaces a colourway's material recipe (usages) — the write-path cut in the R1
// merge (ColorwayDevelopmentInsert.usages was accepted but never written, A3.4). The recipe is a
// colourway-owned sub-aggregate: optimistically locked on the shared tech_card.lock_version, each
// usage references a style BOM line by its stable line_key (S2/S3).
func (s *Server) UpdateColorwayRecipe(ctx context.Context, req *pb_admin.UpdateColorwayRecipeRequest) (*pb_admin.UpdateColorwayRecipeResponse, error) {
	if req.GetColorwayId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "colorway_id is required")
	}
	usages, err := dto.ParseRecipeUsages(req.GetUsages())
	if err != nil {
		if st, ok := apierr.Status(err); ok {
			return nil, st
		}
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	newVersion, err := s.repo.TechCards().UpdateColorwayRecipe(ctx, int(req.GetColorwayId()), int(req.GetExpectedColorwayVersion()), usages)
	if err != nil {
		if st, ok := apierr.Status(err); ok {
			return nil, st
		}
		slog.Default().ErrorContext(ctx, "can't update colourway recipe",
			slog.Int("colorway_id", int(req.GetColorwayId())), slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't update colourway recipe")
	}
	// The recipe IS the material-cost input: leaving cost_price stale until the next card save
	// made pin/norm edits invisible in margins. Best-effort — the write above already succeeded.
	s.reseedColorwayCostAfterRecipe(ctx, int(req.GetColorwayId()))
	return &pb_admin.UpdateColorwayRecipeResponse{LockVersion: int32(newVersion)}, nil
}

// ApplyColorwayPaletteToSlots is the explicit «apply to slots» door (T45, owner's decision 7): the
// named BOM-line slots of a colourway take colours from THAT colourway's saved palette. The palette
// write itself (UpdateColorway development.colours) never reaches the recipe. Semantics are the
// store's (TechCards.ApplyColorwayPaletteToSlots) and the RPC's doc in admin.proto.
//
// No cost reseed afterwards, unlike UpdateColorwayRecipe: a colour is not a cost input, and the one
// row this may add carries no consumption and no pin.
func (s *Server) ApplyColorwayPaletteToSlots(ctx context.Context, req *pb_admin.ApplyColorwayPaletteToSlotsRequest) (*pb_admin.ApplyColorwayPaletteToSlotsResponse, error) {
	if req.GetColorwayId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "colorway_id is required")
	}
	assignments, ve := entity.NormalizePaletteSlotAssignments(dto.ColorwayPaletteSlotAssignmentsFromPb(req.GetAssignments()))
	if ve != nil {
		return nil, apierr.Invalid(ve)
	}
	res, err := s.repo.TechCards().ApplyColorwayPaletteToSlots(ctx, int(req.GetColorwayId()),
		int(req.GetExpectedColorwayVersion()), assignments)
	if err != nil {
		if errors.Is(err, entity.ErrColorwayNoPalette) {
			return nil, apierr.FailedPrecondition(entity.NewFieldViolation("colorway_id", "no_palette",
				fmt.Sprintf("colourway %d", req.GetColorwayId()),
				"save the colourway's palette first (UpdateColorway development.colours), then apply it to slots"))
		}
		if st, ok := apierr.Status(err); ok {
			return nil, st
		}
		slog.Default().ErrorContext(ctx, "can't apply colourway palette to slots",
			slog.Int("colorway_id", int(req.GetColorwayId())), slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't apply the colourway palette to slots")
	}
	return &pb_admin.ApplyColorwayPaletteToSlotsResponse{
		LockVersion: int32(res.LockVersion),
		RowsUpdated: int32(res.RowsUpdated),
		RowsCreated: int32(res.RowsCreated),
	}, nil
}

// reseedColorwayCostAfterRecipe re-seeds ONE colourway's tech-card-sourced cost_price after its
// recipe changed. Mirrors the card-save seed's provenance predicate (NULL or 'tech_card' only) —
// a manual or production-run cost is never clobbered by a recipe edit. Base currency only, like
// every other seed; anything unseedable just leaves the previous figure.
func (s *Server) reseedColorwayCostAfterRecipe(ctx context.Context, colorwayID int) {
	ci, err := s.repo.Products().GetProductCostInfo(ctx, colorwayID)
	if err != nil || ci == nil || !ci.PrimaryTechCardID.Valid {
		return
	}
	techCardID := int(ci.PrimaryTechCardID.Int32)
	card, err := s.repo.TechCards().GetTechCardByIdConsistent(ctx, techCardID)
	if err != nil || card == nil {
		return
	}
	fx := s.costingFx(ctx)
	unit, currency := dto.ComputeColorwayUnitCost(card, colorwayID, fx)
	if !unit.Valid || !strings.EqualFold(currency, cache.GetBaseCurrency()) {
		return
	}
	breakdownJSON := sql.NullString{}
	if bd, ok := dto.ComputeColorwayCostBreakdownBase(card, colorwayID, fx); ok {
		b, merr := json.Marshal(bd)
		if merr != nil {
			slog.Default().ErrorContext(ctx, "can't marshal colourway cost breakdown after recipe write",
				slog.Int("colorway_id", colorwayID), slog.String("err", merr.Error()))
			return
		}
		breakdownJSON = sql.NullString{String: string(b), Valid: true}
	}
	updated, err := s.repo.Products().SeedProductCostFromTechCard(
		ctx, colorwayID, techCardID, card.LockVersion, unit.Decimal, breakdownJSON)
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't reseed colourway cost after recipe write",
			slog.Int("colorway_id", colorwayID), slog.Int("tech_card_id", techCardID),
			slog.Int("tech_card_lock_version", card.LockVersion), slog.String("err", err.Error()))
		return
	}
	if !updated {
		slog.Default().WarnContext(ctx, "colourway cost seed predicate rejected the observed tech card snapshot",
			slog.Int("colorway_id", colorwayID), slog.Int("tech_card_id", techCardID),
			slog.Int("tech_card_lock_version", card.LockVersion))
	}
}

// colorwayWriteError maps a store colourway-write error to a gRPC status: absent style/colourway ->
// NotFound; a stale optimistic version -> Aborted; a business precondition (duplicate colour, frozen)
// -> FailedPrecondition; else Internal.
//
// T45: «duplicate colour» is two refusals since the token split — the SKU colour token is held
// (entity.ErrColorwaySkuTokenTaken) or, until migration 0377, the style already holds the family
// (entity.ErrColorwayFamilyTaken). The store names both; a RAW MySQL 1062 on either index that
// reached here unnamed is classified the same way (entity.ColorwayDuplicateKey) instead of becoming
// a 500 — the backstop's backstop.
func colorwayWriteError(ctx context.Context, op string, id int, err error) error {
	if !errors.Is(err, entity.ErrColorwayColorExists) {
		if dup := entity.ColorwayDuplicateKey(err); dup != nil {
			err = fmt.Errorf("%w: %w", dup, err)
		}
	}
	// A field-tagged refusal (T45: a changed SKU token, a pantone that is the palette's mirror, an
	// unknown translation language, a family nobody named) is the caller's to fix: InvalidArgument
	// with the BadRequest detail, never a 500.
	var ve *entity.ValidationError
	if errors.As(err, &ve) {
		return apierr.Invalid(ve)
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return status.Errorf(codes.NotFound, "colourway/style not found")
	case errors.Is(err, entity.ErrTechCardConflict):
		return status.Errorf(codes.Aborted, "colourway %d was modified concurrently; reload and retry", id)
	case errors.Is(err, entity.ErrColorwayColorExists):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, entity.ErrTechCardReleased):
		return status.Error(codes.FailedPrecondition, entity.ErrTechCardReleased.Error())
	case errors.Is(err, entity.ErrColorwayNotSellable):
		// An auxiliary style refusing colourway work — operator-fixable (flip the card back to
		// sellable, or register a colour variant instead), so FailedPrecondition like every other
		// sellability gate. err, not the bare sentinel: the store names the style and the way out.
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	slog.Default().ErrorContext(ctx, "colourway write failed", slog.String("op", op), slog.Int("colorway_id", id), slog.String("err", err.Error()))
	return status.Errorf(codes.Internal, "can't %s colourway: %v", op, err)
}

// afterColorwayWrite refreshes the server-side hero cache and dictionary counts and triggers storefront
// revalidation after a colourway create/update (matches the legacy UpsertColorway side effects).
func (s *Server) afterColorwayWrite(ctx context.Context, id int) {
	s.afterColorwaysWrite(ctx, []int{id})
}

// afterColorwaysWrite is afterColorwayWrite for several colourways at once (a colour rename).
func (s *Server) afterColorwaysWrite(ctx context.Context, ids []int) {
	if err := s.repo.Hero().RefreshHero(ctx); err != nil {
		slog.Default().ErrorContext(ctx, "can't refresh hero", slog.String("err", err.Error()))
	}
	s.afterColorwaysLifecycleChange(ctx, ids)
}

// ArchiveColorwayByID retires a colourway (archive-not-delete, R6): ACTIVE|HIDDEN -> ARCHIVED. Was
// DeleteColorwayByID (hard delete). The SKU stays frozen and readable; order history is unaffected.
func (s *Server) ArchiveColorwayByID(ctx context.Context, req *pb_admin.ArchiveColorwayByIDRequest) (*pb_admin.ArchiveColorwayByIDResponse, error) {
	if err := s.repo.Products().ArchiveColorway(ctx, int(req.ColorwayId)); err != nil {
		return nil, colorwayTransitionError(ctx, "archive", int(req.ColorwayId), err)
	}
	s.afterColorwayLifecycleChange(ctx, int(req.ColorwayId))
	return &pb_admin.ArchiveColorwayByIDResponse{}, nil
}

// DeleteColorwayByID удаляет колорвей физически — узкая дырка в правиле «архивируем, не удаляем»
// (R6/R9). Довод и граница описаны у RPC в admin.proto и в internal/entity/colorway_deletion.go.
//
// Один RPC с сухим прогоном, а не два: диалог подтверждения и само удаление обязаны отвечать на
// ОДИН вопрос. dry_run = true считает вердикт и ничего не меняет; dry_run = false пере-проверяет
// тот же предикат внутри транзакции и удаляет.
//
// expected_version принимается и НЕ проверяется — прецедент ArchiveColorwayByID, и по тому же
// доводу: при расхождении не происходит ничего. Версия колорвея — это tech_card.lock_version, и ни
// одно из событий, которые здесь решают (продажа, попадание в партию, настил, приход остатка), её
// не двигает; проверка не закрыла бы ни одной настоящей гонки и отказывала бы на правке рецепта
// соседнего колорвея. Гонку закрывает пере-проверка фактов в транзакции.
func (s *Server) DeleteColorwayByID(ctx context.Context, req *pb_admin.DeleteColorwayByIDRequest) (*pb_admin.DeleteColorwayByIDResponse, error) {
	id := int(req.GetColorwayId())
	if id <= 0 {
		return nil, status.Error(codes.InvalidArgument, "colorway_id is required")
	}
	if req.GetDryRun() {
		v, err := s.repo.Products().EvaluateColorwayDeletion(ctx, id)
		if err != nil {
			return nil, colorwayDeleteError(ctx, id, err)
		}
		return pbColorwayDeletionResponse(v, false), nil
	}
	v, err := s.repo.Products().DeleteColorway(ctx, id)
	if err != nil {
		if errors.Is(err, entity.ErrColorwayNotDeletable) && v != nil {
			// Каждый блокер — отдельный field violation. Одной строкой оператор снимал бы
			// перечисленные причины по одной за круг, узнавая следующую только после повторной
			// попытки, — а сервер знал их целиком с первого раза. Исключение ровно одно: блокер
			// `referenced` приходит от FK, которого нет в перечислении сервера, и приезжает
			// В ОДИНОЧКУ, потому что о нём известно только то, что он есть.
			slog.Default().WarnContext(ctx, "colourway delete refused",
				slog.Int("colorway_id", id), slog.String("blockers", v.BlockerSummary()))
			return nil, apierr.FailedPreconditionMany(
				fmt.Sprintf("colourway %s cannot be deleted: %s", v.Label, v.BlockerSummary()),
				v.FieldViolations())
		}
		return nil, colorwayDeleteError(ctx, id, err)
	}
	// ПОЛНЫЙ набор побочных эффектов, а не архивный. Архив оставляет строку живой, поэтому ему
	// хватает пересчёта словарных счётчиков и ревалидации; удаление строку СНОСИТ, и всякий
	// серверный кэш, который её держал, обязан быть перестроен, а не пересчитан. Hero резолвит
	// продукты по id из своего слепка — не обновив его, витрина продолжила бы указывать на
	// несуществующий продукт. Поэтому afterColorwayWrite (RefreshHero + словарь + ревалидация), то
	// есть тот же набор, что у создания и правки колорвея.
	s.afterColorwayWrite(ctx, id)
	return pbColorwayDeletionResponse(v, true), nil
}

// colorwayDeleteError отображает ОСТАЛЬНЫЕ отказы удаления. Неудаляемость обрабатывается выше, у
// вызова: только там на руках вердикт, а без него FailedPrecondition не смог бы назвать причины —
// то есть выродился бы в «нельзя», ради устранения которого фича и написана. Сырой MySQL 1451 сюда
// не доходит вовсе: стор переводит остаточный RESTRICT в блокер `referenced`.
func colorwayDeleteError(ctx context.Context, id int, err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return status.Errorf(codes.NotFound, "colourway %d not found", id)
	}
	if errors.Is(err, entity.ErrColorwayNotDeletable) {
		// Вердикт до сюда не доехал (стор не сумел его посчитать) — сказать нечего, кроме факта.
		return status.Errorf(codes.FailedPrecondition, "colourway %d cannot be deleted", id)
	}
	slog.Default().ErrorContext(ctx, "can't delete colourway",
		slog.Int("colorway_id", id), slog.String("err", err.Error()))
	return status.Errorf(codes.Internal, "can't delete colourway %d", id)
}

// pbColorwayDeletionResponse проецирует вердикт на провод. deleted — параметр, а не поле вердикта:
// вердикт отвечает «можно ли», а «сделано ли» знает только вызвавший путь.
func pbColorwayDeletionResponse(v *entity.ColorwayDeletionVerdict, deleted bool) *pb_admin.DeleteColorwayByIDResponse {
	if v == nil {
		return &pb_admin.DeleteColorwayByIDResponse{Deleted: deleted}
	}
	return &pb_admin.DeleteColorwayByIDResponse{
		Deletable: v.Deletable,
		Blockers:  pbColorwayDeletionEntries(v.Blockers),
		Cascade:   pbColorwayDeletionEntries(v.Cascade),
		Orphans:   pbColorwayDeletionEntries(v.Orphans),
		Deleted:   deleted,
	}
}

func pbColorwayDeletionEntries(in []entity.ColorwayDeletionEntry) []*pb_admin.ColorwayDeletionEntry {
	if len(in) == 0 {
		return nil
	}
	out := make([]*pb_admin.ColorwayDeletionEntry, 0, len(in))
	for _, e := range in {
		out = append(out, &pb_admin.ColorwayDeletionEntry{
			Reason: e.Reason,
			Text:   e.Text,
			Count:  int32(e.Count),
		})
	}
	return out
}

// PublishColorway transitions a DRAFT colourway to ACTIVE (R6). The store enforces the sellable
// preconditions and an optimistic guard on the current lifecycle_status.
func (s *Server) PublishColorway(ctx context.Context, req *pb_admin.PublishColorwayRequest) (*pb_admin.PublishColorwayResponse, error) {
	if err := s.repo.Products().PublishColorway(ctx, int(req.ColorwayId)); err != nil {
		return nil, colorwayTransitionError(ctx, "publish", int(req.ColorwayId), err)
	}
	s.afterColorwayLifecycleChange(ctx, int(req.ColorwayId))
	cw, err := s.getPbColorway(ctx, int(req.ColorwayId))
	if err != nil {
		return nil, err
	}
	return &pb_admin.PublishColorwayResponse{Colorway: cw}, nil
}

// TransitionColorwayStatus applies a non-publish lifecycle edge (R6): ACTIVE<->HIDDEN and
// ACTIVE|HIDDEN->ARCHIVED. DRAFT->ACTIVE uses PublishColorway (it carries preconditions). The store
// validates the edge through the entity state machine, so an illegal target is rejected there.
func (s *Server) TransitionColorwayStatus(ctx context.Context, req *pb_admin.TransitionColorwayStatusRequest) (*pb_admin.TransitionColorwayStatusResponse, error) {
	p := s.repo.Products()
	var op string
	var fn func(context.Context, int) error
	switch req.Target {
	case pb_common.ColorwayLifecycleStatus_COLORWAY_LIFECYCLE_STATUS_HIDDEN:
		// Target HIDDEN is reachable by two legal edges: hide (ACTIVE->HIDDEN) or restore/unarchive
		// (ARCHIVED->HIDDEN). The store router picks the correct one from the colourway's current state
		// (ARCHIVED->ACTIVE directly is not allowed — restore only ever lands on HIDDEN).
		op, fn = "hide/restore", p.TransitionColorwayToHidden
	case pb_common.ColorwayLifecycleStatus_COLORWAY_LIFECYCLE_STATUS_ACTIVE:
		op, fn = "unhide", p.UnhideColorway // ACTIVE via transition = HIDDEN->ACTIVE (unhide); DRAFT->ACTIVE is PublishColorway
	case pb_common.ColorwayLifecycleStatus_COLORWAY_LIFECYCLE_STATUS_ARCHIVED:
		op, fn = "archive", p.ArchiveColorway
	default:
		return nil, status.Errorf(codes.InvalidArgument, "unsupported transition target %v (DRAFT->ACTIVE uses PublishColorway)", req.Target)
	}
	if err := fn(ctx, int(req.ColorwayId)); err != nil {
		return nil, colorwayTransitionError(ctx, op, int(req.ColorwayId), err)
	}
	s.afterColorwayLifecycleChange(ctx, int(req.ColorwayId))
	cw, err := s.getPbColorway(ctx, int(req.ColorwayId))
	if err != nil {
		return nil, err
	}
	return &pb_admin.TransitionColorwayStatusResponse{Colorway: cw}, nil
}

// colorwayTransitionError maps a store lifecycle error to a gRPC status. The store returns descriptive
// wrapped errors (invalid edge, failed preconditions, concurrent change); missing colourway surfaces
// sql.ErrNoRows through the chain.
func colorwayTransitionError(ctx context.Context, op string, id int, err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return status.Errorf(codes.NotFound, "colourway %d not found", id)
	}
	// Domain refusals (invalid edge, unmet publish/sellable preconditions, non-draft relink, frozen
	// siblings) are client-fixable → FailedPrecondition (HTTP 400) and logged at Warn; anything else is
	// infrastructure and must surface as Internal (HTTP 500), logged at Error (review finding
	// backend-003). ErrColorwayNotSellable now types the →ACTIVE completeness gates (missing required
	// currency, no thumbnail, unmet publish preconditions) that previously fell through to Internal.
	if errors.Is(err, entity.ErrColorwayNotDraft) ||
		errors.Is(err, entity.ErrStyleFrozenSiblings) ||
		errors.Is(err, entity.ErrColorwayColorExists) ||
		errors.Is(err, entity.ErrColorwayNotSellable) ||
		strings.Contains(err.Error(), "transition") ||
		strings.Contains(err.Error(), "precondition") {
		slog.Default().WarnContext(ctx, "colourway lifecycle transition refused",
			slog.String("op", op), slog.Int("colorway_id", id), slog.String("err", err.Error()))
		return status.Errorf(codes.FailedPrecondition, "cannot %s colourway %d: %v", op, id, err)
	}
	slog.Default().ErrorContext(ctx, "colourway lifecycle transition failed",
		slog.String("op", op), slog.Int("colorway_id", id), slog.String("err", err.Error()))
	return status.Errorf(codes.Internal, "cannot %s colourway %d: %v", op, id, err)
}

// afterColorwayLifecycleChange refreshes dictionary counts and triggers storefront revalidation after
// a colourway's visibility changes.
func (s *Server) afterColorwayLifecycleChange(ctx context.Context, id int) {
	s.afterColorwaysLifecycleChange(ctx, []int{id})
}

// afterColorwaysLifecycleChange is afterColorwayLifecycleChange for several colourways at once:
// one dictionary refresh, one revalidation naming them all.
func (s *Server) afterColorwaysLifecycleChange(ctx context.Context, ids []int) {
	if di, err := s.repo.Cache().GetDictionaryInfo(ctx); err != nil {
		slog.Default().ErrorContext(ctx, "can't refresh dictionary counts", slog.String("err", err.Error()))
	} else {
		cache.RefreshDictionary(ctx, di)
	}
	s.revalidateAsync(ctx, &dto.RevalidationData{Products: ids, Hero: true})
}

// getPbColorway loads a colourway and projects the admin Colorway (the nested message of ColorwayFull)
// for a transition response.
func (s *Server) getPbColorway(ctx context.Context, id int) (*pb_common.Colorway, error) {
	// includeArchived=false: post-transition reloads land on a non-archived row (hide/unhide/publish ->
	// HIDDEN/ACTIVE, restore -> HIDDEN), so the archived-detail capability is not needed here and stays
	// scoped to GetColorwayByID.
	pf, err := s.repo.Products().GetProductByIdShowHidden(ctx, id, false)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Errorf(codes.NotFound, "colourway %d not found", id)
		}
		return nil, status.Errorf(codes.Internal, "can't load colourway %d: %v", id, err)
	}
	pb, err := dto.ConvertToPbProductFull(pf, cache.ColorDictFor(ctx))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "can't convert colourway %d: %v", id, err)
	}
	return pb.GetColorway(), nil
}

func (s *Server) GetColorwayByID(ctx context.Context, req *pb_admin.GetColorwayByIDRequest) (*pb_admin.GetColorwayByIDResponse, error) {

	// Admin detail: includeArchived=true so an ARCHIVED colourway loads read-only (viewable/restorable in
	// the admin) instead of surfacing as NotFound. This is the only caller that opts into archived detail;
	// the storefront never reaches this path.
	pf, err := s.repo.Products().GetProductByIdShowHidden(ctx, int(req.ColorwayId), true)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Errorf(codes.NotFound, "product not found")
		}
		slog.Default().ErrorContext(ctx, "can't get product by id",
			slog.String("err", err.Error()),
		)
		return nil, status.Errorf(codes.Internal, "failed to get product: %v", err)
	}

	pbPrd, err := dto.ConvertToPbProductFull(pf, cache.ColorDictFor(ctx))
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't convert dto product to proto product",
			slog.String("err", err.Error()),
		)
		return nil, status.Errorf(codes.Internal, "can't convert dto product to proto product")
	}

	// Confidential cost/provenance — admin surface only, on a field of the admin response,
	// and further gated by costing:read (task 19): a scoped account without it gets no cost.
	var costInfo *pb_admin.ColorwayCostInfo
	if read, _ := s.costingAccess(ctx); read {
		if ci, cerr := s.repo.Products().GetProductCostInfo(ctx, int(req.ColorwayId)); cerr != nil {
			slog.Default().ErrorContext(ctx, "can't get product cost info",
				slog.String("err", cerr.Error()))
		} else {
			costInfo = productCostInfoToPb(ci)
		}
	}

	// H1 fix: the recipe is colourway-owned (01-DOMAIN-MODEL §2.3), so GetColorwayByID is the minimum
	// surface that must return it — UpdateColorwayRecipe is a full-replace write, unsafe to edit
	// partially with no matching read (A3.4, the recipe used to be write-only). bomItems/orderQtyBySize
	// come from the owning style, best-effort: a lookup failure degrades to a bare recipe (no derived
	// line_total/size_run_total) rather than failing the whole colourway read.
	usages, err := s.repo.TechCards().GetColorwayRecipe(ctx, int(req.ColorwayId))
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't get colourway recipe",
			slog.Int("colorway_id", int(req.ColorwayId)), slog.String("err", err.Error()))
		return nil, status.Errorf(codes.Internal, "can't get colourway recipe")
	}
	var bomItems []entity.TechCardBomItem
	var pieces []entity.TechCardPiece
	var operations []entity.TechCardOperation
	// linked — артикулы карточки: из них деньги строки берут коэффициент раскроя эффективного
	// артикула (он входит в себестоимость, W3). Best-effort ровно как bomItems рядом: не
	// загрузилась карточка — строки едут без денег вовсе, а не с деньгами без рулона.
	var linked map[int]entity.MaterialWithPrice
	orderQtyBySize := map[int]int{}
	if len(usages) > 0 {
		if styleTC, terr := s.repo.TechCards().GetTechCardById(ctx, pf.Product.StyleId); terr != nil {
			slog.Default().ErrorContext(ctx, "can't load owning style for colourway recipe pricing",
				slog.Int("colorway_id", int(req.ColorwayId)), slog.String("err", terr.Error()))
		} else {
			bomItems = styleTC.BomItems
			pieces = styleTC.Pieces
			operations = styleTC.Operations
			linked = styleTC.LinkedMaterials
			for _, q := range styleTC.SizeQuantities {
				orderQtyBySize[q.SizeId] = q.OrderQty
			}
		}
	}
	usagesPb := dto.ConvertRecipeUsagesToPb(usages, bomItems, pieces, orderQtyBySize, linked, operations)
	if read, _ := s.costingAccess(ctx); !read {
		stripTechCardColorwayUsageCosting(usagesPb)
	}

	return &pb_admin.GetColorwayByIDResponse{
		Colorway: pbPrd,
		CostInfo: costInfo,
		Usages:   usagesPb,
	}, nil

}

// SyncProductCostFromTechCard forces a product's cost_price to be (re)seeded from a tech
// card, overriding any manual value. tech_card_id (when > 0) repoints the product's primary
// card before seeding; otherwise the product's existing primary card is used. The card must
// currently link the product and have a computable unit cost in the base currency.
func (s *Server) SyncColorwayCostFromOwningStyle(ctx context.Context, req *pb_admin.SyncColorwayCostFromOwningStyleRequest) (*pb_admin.SyncColorwayCostFromOwningStyleResponse, error) {
	if _, write := s.costingAccess(ctx); !write {
		return nil, status.Error(codes.PermissionDenied, "costing:write is required to sync a colourway cost from its owning style")
	}
	colorwayID := int(req.ColorwayId)
	if colorwayID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "colorway_id is required")
	}
	ci, err := s.repo.Products().GetProductCostInfo(ctx, colorwayID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "colourway not found")
		}
		slog.Default().ErrorContext(ctx, "can't get colourway cost info", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't get colourway")
	}

	// R4/p019: cost provenance is separated from ownership. The style is derived from the owner relation
	// (the colourway's primary card) and is NEVER repointed by a cost sync — tech_card_id is gone.
	if !ci.PrimaryTechCardID.Valid {
		return nil, status.Error(codes.FailedPrecondition, "colourway has no owning style (primary card) to source cost from")
	}
	techCardID := int(ci.PrimaryTechCardID.Int32)

	card, err := s.repo.TechCards().GetTechCardById(ctx, techCardID)
	if err != nil || card == nil {
		return nil, status.Error(codes.NotFound, "owning style not found")
	}
	// THIS colourway's own cost (its pins, its norms) — not the card-level figure, which is the
	// PRIMARY colourway's and would erase exactly the per-colourway divergence pinning creates.
	unit, currency := dto.ComputeColorwayUnitCost(card, colorwayID, s.costingFx(ctx))
	if !unit.Valid {
		return nil, status.Error(codes.FailedPrecondition,
			"owning style has no base-currency unit cost for this colourway — check the costing, its FX rates and the colourway recipe")
	}
	if !strings.EqualFold(currency, cache.GetBaseCurrency()) {
		return nil, status.Errorf(codes.FailedPrecondition,
			"style unit cost is in %s, not base currency %s", currency, cache.GetBaseCurrency())
	}
	if err := s.repo.Products().ForceSetProductCostPriceFromTechCard(ctx, colorwayID, techCardID, unit.Decimal); err != nil {
		slog.Default().ErrorContext(ctx, "can't sync colourway cost from owning style", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't sync colourway cost")
	}
	return &pb_admin.SyncColorwayCostFromOwningStyleResponse{
		CostPrice:  &pb_decimal.Decimal{Value: unit.Decimal.String()},
		Currency:   currency,
		TechCardId: int32(techCardID),
		Source:     pb_common.ColorwayCostSource_COLORWAY_COST_SOURCE_STYLE,
	}, nil
}

// productCostInfoToPb converts the confidential product cost fields to their admin proto form.
func productCostInfoToPb(ci *entity.ColorwayCostInfo) *pb_admin.ColorwayCostInfo {
	if ci == nil {
		return nil
	}
	out := &pb_admin.ColorwayCostInfo{
		CostPriceSource:      costSourceToPb(ci.CostPriceSource), // R4: string -> ColorwayCostSource enum
		CostSourceTechCardId: ci.CostPriceTechCardID.Int32,       // R4: renamed from cost_price_tech_card_id
		PrimaryTechCardId:    ci.PrimaryTechCardID.Int32,
	}
	if ci.CostPrice.Valid {
		out.CostPrice = &pb_decimal.Decimal{Value: ci.CostPrice.Decimal.String()}
	}
	if ci.CostPriceUpdatedAt.Valid {
		out.CostPriceUpdatedAt = timestamppb.New(ci.CostPriceUpdatedAt.Time)
	}
	return out
}

// costSourceToPb maps the stored cost-provenance label to the ColorwayCostSource enum (R4). The
// legacy "tech_card" provenance is a style-owned cost (the primary card of the owning style), so it
// maps to STYLE.
func costSourceToPb(s sql.NullString) pb_common.ColorwayCostSource {
	if !s.Valid {
		return pb_common.ColorwayCostSource_COLORWAY_COST_SOURCE_UNKNOWN
	}
	switch s.String {
	case "manual":
		return pb_common.ColorwayCostSource_COLORWAY_COST_SOURCE_MANUAL
	case "tech_card", "style":
		return pb_common.ColorwayCostSource_COLORWAY_COST_SOURCE_STYLE
	case "production_run":
		return pb_common.ColorwayCostSource_COLORWAY_COST_SOURCE_PRODUCTION_RUN
	default:
		return pb_common.ColorwayCostSource_COLORWAY_COST_SOURCE_UNKNOWN
	}
}

func (s *Server) GetColorwaysPaged(ctx context.Context, req *pb_admin.GetColorwaysPagedRequest) (*pb_admin.GetColorwaysPagedResponse, error) {

	sfs := make([]entity.SortFactor, 0, len(req.SortFactors))
	for _, sf := range req.SortFactors {
		sfs = append(sfs, dto.ConvertPBCommonSortFactorToEntity(sf))
	}

	// remove duplicates
	sfs = slices.Compact(sfs)

	of := dto.ConvertPBCommonOrderFactorToEntity(req.OrderFactor)

	fc, err := dto.ConvertPBCommonFilterConditionsToEntity(req.FilterConditions, cache.ColorDictFor(ctx))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	// Price sorting requires currency; default to base currency when not specified (admin UX)
	baseCurrency := cache.GetBaseCurrency()
	if baseCurrency == "" {
		baseCurrency = "EUR"
	}
	for _, sf := range sfs {
		if sf == entity.Price {
			if fc == nil {
				fc = &entity.FilterConditions{Currency: baseCurrency}
			} else if fc.Currency == "" {
				fc.Currency = baseCurrency
			}
			break
		}
	}

	// R6/§14.6: show_hidden was replaced by an explicit lifecycle-status filter, now honoured in full. This
	// is the ADMIN service, so we always take the admin store path (showHidden=true): the storefront
	// tier-gating/visibility logic applies ONLY to the storefront (showHidden=false) path and must never
	// gate the admin catalogue. The status set selects which lifecycle states to return — empty =
	// ACTIVE-only default; a set may combine DRAFT/ACTIVE/HIDDEN/ARCHIVED and unions. UNKNOWN/invalid
	// statuses are dropped here (and again, fail-safe, in the store).
	statuses := make([]entity.ColorwayStatus, 0, len(req.Statuses))
	for _, st := range req.Statuses {
		if cs := entity.ColorwayStatus(st); cs.IsValid() {
			statuses = append(statuses, cs)
		}
	}
	limit, offset := clampPagination(int(req.Limit), int(req.Offset))
	prds, total, err := s.repo.Products().GetProductsPaged(ctx, limit, offset, sfs, of, fc, statuses, true)
	if err != nil {
		if err.Error() == "price sorting requires currency to be specified in filter conditions" {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		slog.Default().ErrorContext(ctx, "can't get products paged",
			slog.String("err", err.Error()),
		)
		return nil, status.Errorf(codes.Internal, "can't get products paged")
	}

	prdsPb := make([]*pb_common.Colorway, 0, len(prds))
	for _, prd := range prds {
		pbPrd, err := dto.ConvertEntityProductToCommon(&prd, cache.ColorDictFor(ctx))
		if err != nil {
			slog.Default().ErrorContext(ctx, "can't convert dto product to proto product",
				slog.Int("product_id", prd.Id),
				slog.String("err", err.Error()),
			)
			return nil, status.Errorf(codes.Internal, "can't convert dto product to proto product: product_id=%d: %v", prd.Id, err)
		}
		prdsPb = append(prdsPb, pbPrd)
	}

	return &pb_admin.GetColorwaysPagedResponse{
		Colorways: prdsPb,
		Total:     int32(total),
	}, nil
}

func (s *Server) UpdateVariantStock(ctx context.Context, req *pb_admin.UpdateVariantStockRequest) (*pb_admin.UpdateVariantStockResponse, error) {
	quantity := int(req.Quantity)

	// R2/p012: stock is addressed by the stable variant id (product_size.id) and NEVER creates a variant.
	// Resolve it to the denormalised (product_id, size_id) the stock path keys on; an unknown variant is
	// NOT_FOUND, not a silent implicit insert.
	if req.VariantId <= 0 {
		return nil, status.Error(codes.InvalidArgument, "variant_id is required")
	}
	variant, err := s.repo.Products().GetVariantByID(ctx, int(req.VariantId))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Errorf(codes.NotFound, "variant %d not found", req.VariantId)
		}
		slog.Default().ErrorContext(ctx, "can't resolve variant for stock update", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't resolve variant")
	}
	// R2/0155: an archived variant is retired — its stock is frozen and it rejects stock writes.
	if variant.Status == uint8(entity.VariantStatusArchived) {
		return nil, status.Errorf(codes.FailedPrecondition, "variant %d is archived", req.VariantId)
	}
	productId := variant.ProductId
	sizeId := variant.SizeId

	// Validate mode
	if req.Mode == pb_common.StockAdjustmentMode_STOCK_ADJUSTMENT_MODE_UNSPECIFIED {
		return nil, status.Error(codes.InvalidArgument, "mode is required (set or adjust)")
	}

	// Validate reason is provided
	if req.Reason == pb_common.StockChangeReason_STOCK_CHANGE_REASON_UNSPECIFIED {
		return nil, status.Error(codes.InvalidArgument, "reason is required for stock adjustment")
	}

	// Convert reason enum to string
	reason := dto.StockChangeReasonToString(req.Reason)
	if reason == "" {
		return nil, status.Error(codes.InvalidArgument, "invalid reason value")
	}

	// Get comment if provided
	comment := ""
	if req.Comment != nil {
		comment = *req.Comment
	}

	isSetMode := req.Mode == pb_common.StockAdjustmentMode_STOCK_ADJUSTMENT_MODE_SET
	isAdjustMode := req.Mode == pb_common.StockAdjustmentMode_STOCK_ADJUSTMENT_MODE_ADJUST

	// validation matrix

	switch req.Reason {
	case pb_common.StockChangeReason_STOCK_CHANGE_REASON_STOCK_COUNT:
		// stock_count: allowed only with mode="set", direction not allowed
		if !isSetMode {
			return nil, status.Error(codes.InvalidArgument, "stock_count reason is only allowed with mode=set")
		}
		if req.Direction != pb_common.StockAdjustmentDirection_STOCK_ADJUSTMENT_DIRECTION_UNSPECIFIED {
			return nil, status.Error(codes.InvalidArgument, "direction must not be specified for stock_count reason")
		}

	case pb_common.StockChangeReason_STOCK_CHANGE_REASON_DAMAGE:
		// damage: allowed only with mode="adjust", direction must be "decrease"
		if !isAdjustMode {
			return nil, status.Error(codes.InvalidArgument, "damage reason is only allowed with mode=adjust")
		}
		if req.Direction != pb_common.StockAdjustmentDirection_STOCK_ADJUSTMENT_DIRECTION_DECREASE {
			return nil, status.Error(codes.InvalidArgument, "damage reason requires direction=decrease")
		}

	case pb_common.StockChangeReason_STOCK_CHANGE_REASON_LOSS:
		// loss: allowed only with mode="adjust", direction must be "decrease"
		if !isAdjustMode {
			return nil, status.Error(codes.InvalidArgument, "loss reason is only allowed with mode=adjust")
		}
		if req.Direction != pb_common.StockAdjustmentDirection_STOCK_ADJUSTMENT_DIRECTION_DECREASE {
			return nil, status.Error(codes.InvalidArgument, "loss reason requires direction=decrease")
		}

	case pb_common.StockChangeReason_STOCK_CHANGE_REASON_FOUND:
		// found: allowed only with mode="adjust", direction must be "increase"
		if !isAdjustMode {
			return nil, status.Error(codes.InvalidArgument, "found reason is only allowed with mode=adjust")
		}
		if req.Direction != pb_common.StockAdjustmentDirection_STOCK_ADJUSTMENT_DIRECTION_INCREASE {
			return nil, status.Error(codes.InvalidArgument, "found reason requires direction=increase")
		}

	case pb_common.StockChangeReason_STOCK_CHANGE_REASON_CORRECTION:
		// correction: allowed only with mode="adjust", direction can be increase or decrease
		if !isAdjustMode {
			return nil, status.Error(codes.InvalidArgument, "correction reason is only allowed with mode=adjust")
		}
		if req.Direction == pb_common.StockAdjustmentDirection_STOCK_ADJUSTMENT_DIRECTION_UNSPECIFIED {
			return nil, status.Error(codes.InvalidArgument, "direction is required for correction reason")
		}

	case pb_common.StockChangeReason_STOCK_CHANGE_REASON_RESERVED_RELEASE:
		// reserved_release: allowed only with mode="adjust", direction must be "increase"
		if !isAdjustMode {
			return nil, status.Error(codes.InvalidArgument, "reserved_release reason is only allowed with mode=adjust")
		}
		if req.Direction != pb_common.StockAdjustmentDirection_STOCK_ADJUSTMENT_DIRECTION_INCREASE {
			return nil, status.Error(codes.InvalidArgument, "reserved_release reason requires direction=increase")
		}

	case pb_common.StockChangeReason_STOCK_CHANGE_REASON_OTHER:
		// other: allowed only with mode="adjust", direction can be increase or decrease, comment required
		if !isAdjustMode {
			return nil, status.Error(codes.InvalidArgument, "other reason is only allowed with mode=adjust")
		}
		if req.Direction == pb_common.StockAdjustmentDirection_STOCK_ADJUSTMENT_DIRECTION_UNSPECIFIED {
			return nil, status.Error(codes.InvalidArgument, "direction is required for other reason")
		}
		if comment == "" {
			return nil, status.Error(codes.InvalidArgument, "comment is required when reason is other")
		}

	default:
		return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("unsupported reason for manual stock adjustment: %s", reason))
	}

	// quantity validation

	if isSetMode {
		// mode="set": quantity means final stock value, must be >= 0
		if quantity < 0 {
			return nil, status.Error(codes.InvalidArgument, "quantity must be >= 0 for mode=set")
		}
	}

	if isAdjustMode {
		// mode="adjust": quantity means delta amount, must be > 0
		if quantity <= 0 {
			return nil, status.Error(codes.InvalidArgument, "quantity must be > 0 for mode=adjust")
		}
		// direction is required for adjust mode (already validated per-reason above)
		if req.Direction == pb_common.StockAdjustmentDirection_STOCK_ADJUSTMENT_DIRECTION_UNSPECIFIED {
			return nil, status.Error(codes.InvalidArgument, "direction is required for mode=adjust")
		}
	}

	// Resolve the operation into mode + amount for the store, which reads+computes+writes atomically
	// under a row lock (problem 025): mode=set passes the absolute value, mode=adjust passes a signed
	// delta so concurrent adjustments compose instead of both overwriting a stale-read absolute.
	var mode entity.StockUpdateMode
	var amount int
	if isSetMode {
		mode = entity.StockUpdateModeSet
		amount = quantity
	} else {
		mode = entity.StockUpdateModeAdjust
		if req.Direction == pb_common.StockAdjustmentDirection_STOCK_ADJUSTMENT_DIRECTION_INCREASE {
			amount = quantity
		} else {
			amount = -quantity
		}
	}

	previousQuantity, newQuantityDecimal, err := s.repo.Products().UpdateProductSizeStockWithHistory(ctx, productId, sizeId, mode, amount, reason, comment)
	if err != nil {
		var verr *entity.ValidationError
		if errors.As(err, &verr) {
			return nil, status.Error(codes.InvalidArgument, verr.Message)
		}
		slog.Default().ErrorContext(ctx, "can't update product size stock",
			slog.String("err", err.Error()),
		)
		return nil, status.Errorf(codes.Internal, "can't update product size stock")
	}

	// Waitlist notification from the REAL committed transition (0 -> >0), using the store's locked
	// before/after — not a pre-read value that a concurrent adjustment could have invalidated.
	if previousQuantity.LessThanOrEqual(decimal.Zero) && newQuantityDecimal.GreaterThan(decimal.Zero) {
		// Trigger waitlist notifications asynchronously. This is a detached, best-effort side
		// effect; a panic inside it (DB, DTO render, mail) must be logged with a stack and
		// swallowed, never crash the single-process backend that also serves payments and
		// webhooks.
		//
		// The goroutine must NOT run on the request context: that context is cancelled the
		// moment this RPC returns, which would kill the notification mid-flight. It runs on
		// context.WithoutCancel instead, which keeps the request's values (trace/log
		// correlation) while dropping its cancellation — and unlike revalidateAsync's
		// s.revalCtx it is deliberately not cancelled at shutdown, because this 0 -> >0
		// transition fires exactly once: an aborted notification is never retried and those
		// customers simply never hear that their size is back. It is registered in revalWG
		// like revalidateAsync so shutdown still bounded-waits for it before the DB closes.
		notifyCtx := context.WithoutCancel(ctx)
		s.revalWG.Add(1)
		go func() {
			defer s.revalWG.Done()
			defer saferun.Recover(notifyCtx, "notify-waitlist")
			s.notifyWaitlist(notifyCtx, productId, sizeId)
		}()
	}

	s.revalidateAsync(ctx, &dto.RevalidationData{
		Products: []int{productId},
		Hero:     true,
	})
	return &pb_admin.UpdateVariantStockResponse{}, nil
}

func (s *Server) ListStockChangeHistory(ctx context.Context, req *pb_admin.ListStockChangeHistoryRequest) (*pb_admin.ListStockChangeHistoryResponse, error) {
	var productId, sizeId *int
	if req.ColorwayId != 0 {
		pid := int(req.ColorwayId)
		productId = &pid
	}
	if req.SizeId != nil && *req.SizeId != 0 {
		sid := int(*req.SizeId)
		sizeId = &sid
	}
	var dateFrom, dateTo *time.Time
	if req.DateFrom != nil {
		t := req.DateFrom.AsTime()
		dateFrom = &t
	}
	if req.DateTo != nil {
		t := req.DateTo.AsTime()
		dateTo = &t
	}
	limit := int(req.Limit)
	offset := int(req.Offset)
	if offset < 0 {
		offset = 0
	}
	// limit=0 means not set -> return all records; otherwise cap at 100
	if limit > 0 && limit > 100 {
		limit = 100
	}
	orderFactor := entity.Descending
	if req.OrderFactor != nil {
		orderFactor = dto.ConvertPBCommonOrderFactorToEntity(*req.OrderFactor)
	}

	sourceFilter := dto.StockChangeSourceToFilterString(req.Source)
	changes, total, err := s.repo.Products().GetStockChangeHistory(ctx, productId, sizeId, dateFrom, dateTo, sourceFilter, limit, offset, orderFactor)
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't get stock change history",
			slog.String("err", err.Error()),
		)
		return nil, status.Errorf(codes.Internal, "can't get stock change history")
	}

	pbChanges := make([]*pb_common.StockChange, 0, len(changes))
	for _, c := range changes {
		pbChanges = append(pbChanges, dto.StockChangeToProto(&c))
	}
	return &pb_admin.ListStockChangeHistoryResponse{
		Changes: pbChanges,
		Total:   int32(total),
	}, nil
}

// ListStockChanges returns simplified stock changes for reporting.
func (s *Server) ListStockChanges(ctx context.Context, req *pb_admin.ListStockChangesRequest) (*pb_admin.ListStockChangesResponse, error) {
	// Validate required fields
	if req.From == nil || req.To == nil {
		return nil, status.Error(codes.InvalidArgument, "from and to dates are required")
	}

	dateFrom := req.From.AsTime()
	dateTo := req.To.AsTime()

	// Validate date range
	if dateTo.Before(dateFrom) {
		return nil, status.Error(codes.InvalidArgument, "to date must be after from date")
	}

	// Set defaults and limits
	limit := int(req.Limit)
	// If limit is negative, return all records (no pagination)
	// If limit is 0, use default of 100
	// If limit > 0 and <= 10000, use as specified
	if limit == 0 {
		limit = 100 // Default pagination
	} else if limit > 0 && limit > 10000 {
		limit = 10000 // Max limit for safety
	}
	// If limit < 0, it means "return all" - pass it as-is to repository
	offset := int(req.Offset)

	// Optional filters
	var productId *int
	if req.ColorwayId != nil {
		pid := int(*req.ColorwayId)
		productId = &pid
	}

	var sizeId *int
	if req.SizeId != nil {
		sid := int(*req.SizeId)
		sizeId = &sid
	}
	var runFilter *int
	if req.ProductionRunId != nil && *req.ProductionRunId > 0 {
		rid := int(*req.ProductionRunId)
		runFilter = &rid
	}

	// Convert source enum to string (empty string for UNSPECIFIED = no filter)
	source := dto.StockChangeSourceToFilterString(req.Source)

	// Sort by direction (default = unspecified = no direction filter)
	var sortByDirection entity.StockAdjustmentDirection
	if req.SortByDirection != nil {
		switch *req.SortByDirection {
		case pb_common.StockAdjustmentDirection_STOCK_ADJUSTMENT_DIRECTION_INCREASE:
			sortByDirection = entity.StockAdjustmentDirectionIncrease
		case pb_common.StockAdjustmentDirection_STOCK_ADJUSTMENT_DIRECTION_DECREASE:
			sortByDirection = entity.StockAdjustmentDirectionDecrease
		}
	}

	// Order factor (default DESC = newest first)
	orderFactor := entity.Descending
	if req.OrderFactor != nil {
		orderFactor = dto.ConvertPBCommonOrderFactorToEntity(*req.OrderFactor)
	}

	// Get data from repository
	changes, total, err := s.repo.Products().GetStockChanges(ctx, dateFrom, dateTo, productId, sizeId, source, runFilter, limit, offset, sortByDirection, orderFactor)
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't get stock changes",
			slog.String("err", err.Error()),
		)
		return nil, status.Error(codes.Internal, "failed to get stock changes")
	}

	// Map to proto
	protoChanges := make([]*pb_admin.StockChangeRow, 0, len(changes))
	for i := range changes {
		protoChanges = append(protoChanges, dto.StockChangeRowToProto(&changes[i]))
	}

	return &pb_admin.ListStockChangesResponse{
		Changes: protoChanges,
		Total:   int32(total),
	}, nil
}

// notifyWaitlist processes waitlist entries and sends back-in-stock notifications. It must be
// handed an uncancellable context (see the caller): it used to substitute context.Background()
// for whatever it was given, which hid the fact that its caller was passing a request context.
func (s *Server) notifyWaitlist(notifyCtx context.Context, productId int, sizeId int) {
	if s.noShop {
		return
	}
	// Get product details (includeArchived=false: a waitlist notification never targets an archived colourway)
	product, err := s.repo.Products().GetProductByIdShowHidden(notifyCtx, productId, false)
	if err != nil {
		slog.Default().ErrorContext(notifyCtx, "can't get product for waitlist notification",
			slog.String("err", err.Error()),
			slog.Int("productId", productId),
		)
		return
	}

	// Get waitlist entries with buyer names in a single query
	entriesWithNames, err := s.repo.Products().GetWaitlistEntriesWithBuyerNames(notifyCtx, productId, sizeId)
	if err != nil {
		slog.Default().ErrorContext(notifyCtx, "can't get waitlist entries with buyer names",
			slog.String("err", err.Error()),
			slog.Int("productId", productId),
			slog.Int("sizeId", sizeId),
		)
		return
	}

	if len(entriesWithNames) == 0 {
		return
	}

	// Send emails to all waitlist entries and remove them
	for _, entry := range entriesWithNames {
		// Build buyer name from the entry data
		buyerName := ""
		if entry.FirstName.Valid && entry.FirstName.String != "" {
			buyerName = entry.FirstName.String
			if entry.LastName.Valid && entry.LastName.String != "" {
				buyerName = fmt.Sprintf("%s %s", entry.FirstName.String, entry.LastName.String)
			}
		}

		// Convert to back-in-stock DTO with buyer name
		productDetails := dto.ProductFullToBackInStock(product, sizeId, buyerName, entry.Email)

		err = s.mailer.SendBackInStock(notifyCtx, s.repo, entry.Email, productDetails)
		if err != nil {
			slog.Default().ErrorContext(notifyCtx, "can't send back in stock email",
				slog.String("err", err.Error()),
				slog.String("email", entry.Email),
				slog.Int("productId", productId),
				slog.Int("sizeId", sizeId),
			)
			// Continue processing other entries even if one fails
		} else {
			// Remove from waitlist after successful email queue
			err = s.repo.Products().RemoveFromWaitlist(notifyCtx, productId, sizeId, entry.Email)
			if err != nil {
				slog.Default().ErrorContext(notifyCtx, "can't remove from waitlist",
					slog.String("err", err.Error()),
					slog.String("email", entry.Email),
					slog.Int("productId", productId),
					slog.Int("sizeId", sizeId),
				)
			}
		}
	}
}

// ListProductWaitlist reads the storefront's back-in-stock waitlist (Phase 9, plan 13 §6) — a
// demand signal that was written since 0010 but never admin-readable. Optional product filter,
// newest first; emails are customer PII, gated by the products:read section via the interceptor.
func (s *Server) ListProductWaitlist(ctx context.Context, req *pb_admin.ListProductWaitlistRequest) (*pb_admin.ListProductWaitlistResponse, error) {
	var productID *int
	if req.ProductId != nil && *req.ProductId > 0 {
		pid := int(*req.ProductId)
		productID = &pid
	}
	limit, offset := clampPagination(int(req.Limit), int(req.Offset))
	entries, total, err := s.repo.Products().ListWaitlist(ctx, productID, limit, offset)
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't list product waitlist", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't list product waitlist")
	}
	// Customer identity is ORDERS-side PII: a products-only role sees the demand signal
	// (which product/size, when) with the identity masked (final-review MEDIUM).
	showPII := ordersReadAccess(ctx)
	out := make([]*pb_admin.ProductWaitlistEntry, 0, len(entries))
	for _, e := range entries {
		pe := &pb_admin.ProductWaitlistEntry{
			Id:        int32(e.Id),
			ProductId: int32(e.ProductId),
			SizeId:    int32(e.SizeId),
			CreatedAt: timestamppb.New(e.CreatedAt),
		}
		if showPII {
			pe.Email = e.Email
			pe.FirstName = e.FirstName.String
			pe.LastName = e.LastName.String
		} else {
			pe.Email = maskWaitlistEmail(e.Email)
		}
		out = append(out, pe)
	}
	return &pb_admin.ListProductWaitlistResponse{Entries: out, Total: int32(total)}, nil
}
