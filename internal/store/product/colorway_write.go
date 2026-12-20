package product

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/jekabolt/grbpwr-manager/internal/cache"
	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
	"github.com/shopspring/decimal"
)

// CreateColorway creates a new DRAFT colourway attached to an EXISTING style (R2/R4 write
// decomposition — the North Star replacement for the coupled AddProduct/UpsertColorway). It writes
// ONLY colourway-owned data: the product row (DRAFT, no SKU minted until publish), its merch
// translations, media, tags and prices. It NEVER synthesises a style, NEVER writes style facts (those
// are UpdateStyle's, R4/§14.7), creates NO variants (CreateVariant) and touches NO size chart
// (UpdateStyleSizeChart). The style must exist (sql.ErrNoRows otherwise -> NOT_FOUND).
//
// T45: prd.ProductBodyInsert.ColorCode is the dictionary FAMILY (already resolved by the caller); the
// SKU colour token is minted here (decideNewColorwaySkuToken) and is unique per style — or restored
// verbatim for the archive press (RestoreSkuColorToken), entity.ErrColorwaySkuTokenTaken when the
// style holds it. Until migration 0377 drops uniq_product_style_color a family may NOT yet repeat
// within a style, and that refusal arrives as entity.ErrColorwayFamilyTaken; both are
// entity.ErrColorwayColorExists. The development block carries the palette and the name
// translations, and a palette needs a name (entity.CheckColorwayPaletteName), refused before any
// write.
func (s *Store) CreateColorway(ctx context.Context, styleID int, prd *entity.ColorwayInsert, mediaIDs []int, tags []entity.ColorwayTagInsert, prices []entity.ColorwayPriceInsert, dev *entity.ColorwayDevelopmentPatch) (int, error) {
	// R9: verify the in-memory dictionary is current before this dictionary-dependent write (the color
	// name/SKU segment resolves color_code, the label reads country).
	if _, err := cache.EnsureDictionaryFresh(ctx, s.repFunc().Dictionary(), s.repFunc().Cache()); err != nil {
		return 0, fmt.Errorf("can't refresh dictionary before colourway create: %w", err)
	}
	// CreateColorway always mints a DRAFT (below); a DRAFT may carry zero or partial prices, so only the
	// always-on per-price checks run here. Required-currency COMPLETENESS is enforced later, on the
	// →ACTIVE edge (PublishColorway / unhide, lifecycle.go) — a price that IS supplied is still validated.
	if err := validateColorwayPrices(prices); err != nil {
		return 0, fmt.Errorf("price validation failed: %w", err)
	}
	var colorwayID int
	err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		// The style must already exist and remain authorable; adding colourway content to a released
		// card is frozen just like editing an existing colourway.
		if err := storeutil.RequireMutableTechCard(ctx, rep.DB(), styleID); err != nil {
			return err
		}
		// A colourway belongs only to a SELLABLE style. An auxiliary card produces a warehouse
		// material, not a product, so a colourway under one is a dead end by construction: it can
		// never publish (checkOwningStyleSellable refuses every non-archive edge), and meanwhile a
		// DRAFT counts as live and pins the card's purpose — leaving the operator with a colourway
		// they cannot use and a purpose they cannot flip back. Two comments elsewhere have claimed
		// this check lived here since PR6; it did not, and this is it.
		if err := requireSellableStyle(ctx, rep.DB(), styleID); err != nil {
			return err
		}
		// T45: a palette colourway carries its own name — refused here, before the first write.
		if dev.MainColour() != nil {
			name := ""
			if dev.Name != nil {
				name = *dev.Name
			}
			if ve := entity.CheckColorwayPaletteName(true, name, true); ve != nil {
				return ve
			}
		}
		// T45: the SKU colour token is unique per style. It is minted here, inside the transaction,
		// against every token the style holds (see decideNewColorwaySkuToken).
		token, err := decideNewColorwaySkuToken(ctx, rep.DB(), styleID, prd, dev)
		if err != nil {
			return err
		}
		prd.ProductBodyInsert.SkuColorToken = token
		// Default an unset/negative sale percentage to 0 (matches the legacy create path).
		if !prd.ProductBodyInsert.SalePercentage.Valid || prd.ProductBodyInsert.SalePercentage.Decimal.LessThan(decimal.Zero) {
			prd.ProductBodyInsert.SalePercentage = decimal.NullDecimal{Valid: true, Decimal: decimal.NewFromFloat(0)}
		}
		// DRAFT: no SKU is minted (base SKU is built at publish), no variants, no chart, no style facts.
		colorwayID, err = insertProduct(ctx, rep.DB(), prd, styleID, int(entity.ColorwayStatusDraft))
		if err != nil {
			return fmt.Errorf("can't insert colourway: %w", err)
		}
		if err := initializeColorwayOwnershipMirrors(ctx, rep.DB(), styleID, colorwayID); err != nil {
			return err
		}
		// A DRAFT may carry zero merch translations at create time — the inline "New Colourway" sends
		// none (colorCode is its sole required value); they are filled in later from the product manager.
		// Skip the insert when empty (insertProductTranslations rejects an empty slice), mirroring
		// UpdateColorway's sparse semantics below. A default-language translation is REQUIRED only to go
		// ACTIVE, gated on the →ACTIVE edge (checkColorwayPublishPreconditions: "no default-language
		// translation") — so this relaxation never lets a nameless colourway reach the storefront.
		if len(prd.Translations) > 0 {
			if err := insertProductTranslations(ctx, rep.DB(), colorwayID, prd.Translations); err != nil {
				return fmt.Errorf("can't insert colourway translations: %w", err)
			}
		}
		if err := insertMedia(ctx, rep.DB(), mediaIDs, colorwayID); err != nil {
			return fmt.Errorf("can't insert colourway media: %w", err)
		}
		if _, err := insertTags(ctx, rep.DB(), tags, colorwayID); err != nil {
			return fmt.Errorf("can't insert colourway tags: %w", err)
		}
		if err := insertProductPrices(ctx, rep.DB(), colorwayID, prices); err != nil {
			return fmt.Errorf("can't insert colourway prices: %w", err)
		}
		// PLM/lab-dip block, if the caller supplied one. A colourway is usually created before any dye
		// work starts, so this is normally nil — but the same call creates draft colourways from a
		// colour plan, and those arrive with a dev code and a pending lab dip already attached. T45: the
		// block also carries the palette and the name translations, and product.color follows them.
		if err := applyColorwayDevelopmentBlock(ctx, rep.DB(), colorwayID, dev); err != nil {
			return err
		}
		if err := SyncPickedBomRecipe(ctx, rep.DB(), styleID); err != nil {
			return err
		}
		return refreshColorwayDisplayName(ctx, rep.DB(), colorwayID)
	})
	if err != nil {
		return 0, err
	}
	return colorwayID, nil
}

// requireSellableStyle refuses to attach colourway work to an AUXILIARY style. It is the create-time
// twin of checkOwningStyleSellable (lifecycle.go), which guards every edge that brings an existing
// colourway back out of the archive, and it returns the same sentinel so both refusals reach the
// operator as one FailedPrecondition with the same wording. Runs on the caller's db so the check
// holds inside the create transaction.
//
// A missing style is not this function's error to report: the FK and the surrounding write already
// surface it as sql.ErrNoRows → NOT_FOUND.
func requireSellableStyle(ctx context.Context, db dependency.DB, styleID int) error {
	row, err := storeutil.QueryNamedOne[struct {
		Purpose string `db:"purpose"`
	}](ctx, db, `SELECT purpose FROM tech_card WHERE id = :id`, map[string]any{"id": styleID})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("load style %d purpose: %w", styleID, err)
	}
	if entity.TechCardPurpose(row.Purpose) == entity.TechCardPurposeAuxiliary {
		return fmt.Errorf("%w: style %d is auxiliary, which produces a warehouse material rather than a product; register a colour variant on the card instead, or make the style sellable first",
			entity.ErrColorwayNotSellable, styleID)
	}
	return nil
}

// UpdateColorway patches a colourway's own fields under an optimistic guard on its style's shared
// tech_card.lock_version (R2/R4). It updates ONLY colourway-owned data (the merch row, translations,
// media, tags, prices) and re-mints the SKU (a no-op on a frozen colourway). It never touches style
// facts, variants, stock or the size chart. A stale expected version (or a concurrent bump) is
// entity.ErrTechCardConflict (ABORTED); an absent colourway is sql.ErrNoRows (NOT_FOUND). Lifecycle is
// never changed here (R6). Returns the new shared lock_version.
//
// T45:
//   - prd == nil writes the development block ALONE (an update_mask entirely under `development`):
//     the merch row, translations, media, tags and prices are not touched;
//   - an empty family (prd.ProductBodyInsert.ColorCode) keeps the stored one, unless the write
//     changes the main hex — then the nearest family to the new hex (storedFamilyOnUpdate);
//   - a colourway under the placeholder family (entity.ColorCodeUnknown) takes the nearest family
//     as soon as a write states a non-blank main hex — a development-only write included, which
//     otherwise never touches the family; the family is written before the development block, so
//     the display-name refresh sees it (storedFamilyOnUpdate);
//   - the SKU colour token is immutable: an echo that differs from the stored token is refused with a
//     field violation, and a family change no longer moves the SKU (the SKU is built from the token);
//   - a row an older binary inserted (token NULL) gets its token pinned first (pinLegacySkuToken);
//   - a palette needs a name: giving a nameless colourway its first palette, or clearing the name of
//     one that has a palette, is refused before any write (checkPaletteNameOnUpdate);
//   - until migration 0377, a family change onto a sibling's family is refused by
//     uniq_product_style_color, answered as entity.ErrColorwayFamilyTaken (colorwayDuplicate).
func (s *Store) UpdateColorway(ctx context.Context, colorwayID, expectedVersion int, prd *entity.ColorwayInsert, mediaIDs []int, tags []entity.ColorwayTagInsert, prices []entity.ColorwayPriceInsert, dev *entity.ColorwayDevelopmentPatch) (int, error) {
	if _, err := cache.EnsureDictionaryFresh(ctx, s.repFunc().Dictionary(), s.repFunc().Cache()); err != nil {
		return 0, fmt.Errorf("can't refresh dictionary before colourway update: %w", err)
	}
	// Sparse update (update_mask presence semantics): an empty translations/media/tags/prices slice
	// means "leave unchanged", so an admin panel loading and re-sending the full colourway is the norm
	// and a partial payload never wipes data. The scalar merch row is always full-replaced.
	// Per-price validity is always enforced on any supplied price. The required-currency COMPLETENESS
	// gate, however, is skipped for a DRAFT (it may hold partial prices) and applied only to an
	// already-published colourway — decided inside the tx below against the persisted lifecycle_status,
	// so a live/hidden colourway can never have its complete price set replaced with a partial one.
	if prd == nil {
		// Development-only write (T45): nothing merchandising-shaped rides along.
		mediaIDs, tags, prices = nil, nil, nil
	}
	if len(prices) > 0 {
		if err := validateColorwayPrices(prices); err != nil {
			return 0, fmt.Errorf("price validation failed: %w", err)
		}
	}
	var newLockVersion int
	err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		// The colourway's optimistic version is its style's shared tech_card.lock_version (R2/R4).
		cur, err := storeutil.QueryNamedOne[struct {
			StyleID         int            `db:"style_id"`
			LockVersion     int            `db:"lock_version"`
			LifecycleStatus uint8          `db:"lifecycle_status"`
			ColorCode       string         `db:"color_code"`
			SkuColorToken   sql.NullString `db:"sku_color_token"`
			DevName         sql.NullString `db:"dev_name"`
			DevHex          sql.NullString `db:"dev_hex"`
		}](ctx, rep.DB(),
			`SELECT p.style_id, p.lifecycle_status, p.color_code, p.sku_color_token, p.dev_name, p.dev_hex, t.lock_version
			 FROM product p JOIN tech_card t ON t.id = p.style_id WHERE p.id = :id`,
			map[string]any{"id": colorwayID})
		if err != nil {
			return err // sql.ErrNoRows -> NOT_FOUND upstream
		}
		if err := storeutil.RequireMutableTechCard(ctx, rep.DB(), cur.StyleID); err != nil {
			return err
		}
		if cur.LockVersion != expectedVersion {
			return entity.ErrTechCardConflict
		}
		// T45: a palette colourway keeps a name — checked before the first write of this update.
		if err := checkPaletteNameOnUpdate(ctx, rep.DB(), colorwayID, cur.DevName, dev); err != nil {
			return err
		}
		// T45: the token must be settled before anything below can move the family.
		token, err := pinLegacySkuToken(ctx, rep.DB(), colorwayID, cur.StyleID, cur.ColorCode, cur.SkuColorToken, cur.DevName)
		if err != nil {
			return err
		}
		if prd == nil && cur.ColorCode == entity.ColorCodeUnknown {
			// A development-only write leaves the family alone, except that a colourway under the
			// placeholder UNK takes the nearest family with its first stated main hex (gated on UNK:
			// for any other stored family storedFamilyOnUpdate would follow a changed hex, which a
			// development-only write must never do). Written before the development block so the
			// display-name refresh below sees the new family.
			if family := storedFamilyOnUpdate(cur.ColorCode, cur.DevHex, dev, cache.ColorDictFor(ctx).All()); family != cur.ColorCode {
				if err := storeutil.ExecNamed(ctx, rep.DB(),
					`UPDATE product SET color_code = :family WHERE id = :id`,
					map[string]any{"family": family, "id": colorwayID}); err != nil {
					return fmt.Errorf("can't file colourway %d under family %s: %w", colorwayID, family, err)
				}
			}
		}
		if prd != nil {
			if echo := prd.ProductBodyInsert.SkuColorToken; echo != "" && echo != token {
				return entity.NewFieldViolation("merchandising.sku_color_token", "immutable",
					fmt.Sprintf("%s (stored %s)", echo, token),
					"the SKU colour token is minted once, when the colourway is created, and never changes; "+
						"send it empty or unchanged")
			}
			if prd.ProductBodyInsert.ColorCode == "" {
				prd.ProductBodyInsert.ColorCode = storedFamilyOnUpdate(cur.ColorCode, cur.DevHex, dev, cache.ColorDictFor(ctx).All())
			}
			if !prd.ProductBodyInsert.SalePercentage.Valid || prd.ProductBodyInsert.SalePercentage.Decimal.LessThan(decimal.Zero) {
				prd.ProductBodyInsert.SalePercentage = decimal.NullDecimal{Valid: true, Decimal: decimal.NewFromFloat(0)}
			}
			// Colourway-owned columns only — never style facts, variants or the chart.
			if err := updateColorwayRow(ctx, rep.DB(), prd, colorwayID); err != nil {
				return fmt.Errorf("can't update colourway %d: %w", colorwayID,
					colorwayDuplicate(err, cur.StyleID, token, prd.ProductBodyInsert.ColorCode))
			}
		}
		// PLM/lab-dip block (dev_* / lab_dip_*), merged rather than replaced, plus the palette and the
		// name translations (T45) — see applyColorwayDevelopmentBlock. Same transaction and same lock
		// bump as the merch row: a lab-dip decision is a mutation of the style aggregate like any other
		// colourway edit.
		if err := applyColorwayDevelopmentBlock(ctx, rep.DB(), colorwayID, dev); err != nil {
			return err
		}
		// product.color follows the family, the name and the palette (T45).
		if err := refreshColorwayDisplayName(ctx, rep.DB(), colorwayID); err != nil {
			return err
		}
		if prd != nil && len(prd.Translations) > 0 {
			if err := insertProductTranslations(ctx, rep.DB(), colorwayID, prd.Translations); err != nil {
				return fmt.Errorf("can't update colourway %d translations: %w", colorwayID, err)
			}
		}
		if len(mediaIDs) > 0 {
			if err := updateProductMedia(ctx, rep.DB(), colorwayID, mediaIDs); err != nil {
				return fmt.Errorf("can't update colourway %d media: %w", colorwayID, err)
			}
		}
		if len(tags) > 0 {
			if err := updateProductTags(ctx, rep.DB(), colorwayID, tags); err != nil {
				return fmt.Errorf("can't update colourway %d tags: %w", colorwayID, err)
			}
		}
		if len(prices) > 0 {
			// A published (non-DRAFT) colourway's price set must stay complete: refuse a partial
			// replacement that would drop a required currency from a live/hidden colourway. A DRAFT is
			// exempt — its completeness is enforced when it is published (→ACTIVE edge).
			if entity.ColorwayStatus(cur.LifecycleStatus) != entity.ColorwayStatusDraft {
				if err := validateRequiredCurrenciesPresent(prices); err != nil {
					return fmt.Errorf("price validation failed: %w", err)
				}
			}
			if err := upsertProductPrices(ctx, rep.DB(), colorwayID, prices); err != nil {
				return fmt.Errorf("can't update colourway %d prices: %w", colorwayID, err)
			}
		}
		// Re-mint the base/variant SKUs while unlocked (no-op frozen). Since T45 the colour segment is
		// the immutable token, so a family change no longer moves the SKU.
		if err := MintProductSKUs(ctx, rep.DB(), colorwayID); err != nil {
			return fmt.Errorf("can't re-mint colourway %d SKUs: %w", colorwayID, err)
		}
		// Bump the shared optimistic lock under the guard, so a concurrent style/colourway edit holding
		// the old version is rejected (a colourway edit is a mutation of the style aggregate).
		rows, err := storeutil.ExecNamedRows(ctx, rep.DB(),
			`UPDATE tech_card SET lock_version = lock_version + 1 WHERE id = :id AND lock_version = :expected`,
			map[string]any{"id": cur.StyleID, "expected": expectedVersion})
		if err != nil {
			return fmt.Errorf("bump colourway %d lock: %w", colorwayID, err)
		}
		if rows == 0 {
			return entity.ErrTechCardConflict
		}
		newLockVersion = expectedVersion + 1
		return nil
	})
	if err != nil {
		return 0, err
	}
	return newLockVersion, nil
}

// storedFamilyOnUpdate is the family an UpdateColorway files the colourway under when the request
// names none (the API leaves that to the store on update). The stored family stays — it may be one
// the owner picked by hand that is not the nearest (prod: «Classic White» #F5F5F0 under WHT, not
// OFW) — unless this write changes the main hex: a palette or dev_hex whose hex differs from the
// stored product.dev_hex (the palette's main-colour mirror; trimmed, case-insensitive; a NULL or
// blank stored hex differs from any stated one). Then it is the non-archived dictionary family
// nearest to the NEW hex, and still the stored family when nothing can be compared.
//
// The placeholder family entity.ColorCodeUnknown is never a hand-picked one, so it does not wait for
// a hex CHANGE: a write that states a non-blank main hex — even the stored one re-sent — files the
// colourway under the nearest family, and it stays UNK when nothing can be compared (or the stated
// hex is blank). UpdateColorway applies this on a development-only write too.
func storedFamilyOnUpdate(storedFamily string, storedHex sql.NullString, dev *entity.ColorwayDevelopmentPatch, colors []entity.Color) string {
	if !dev.WritesMainHex() {
		return storedFamily
	}
	newHex := dev.MainHex()
	if storedFamily == entity.ColorCodeUnknown {
		if newHex == "" {
			return storedFamily
		}
		if nearest, ok := entity.NearestColourFamily(newHex, colors); ok {
			return nearest.Code
		}
		return storedFamily
	}
	if strings.EqualFold(newHex, strings.TrimSpace(storedHex.String)) {
		return storedFamily // the same main hex re-sent (or blank both times)
	}
	if nearest, ok := entity.NearestColourFamily(newHex, colors); ok {
		return nearest.Code
	}
	return storedFamily
}

// UpdateColorwayCountry writes a colourway's country of origin ALONE (labels rework D-02: an
// UpdateColorway whose update_mask is exactly `country_code`) under the same optimistic guard as
// UpdateColorway — the style's shared tech_card.lock_version — and returns the new version. It sets
// product.country_code (the ISO-2 code, which must be in the seeded country dictionary: an unknown
// code is a field violation on `country_code`) and product.country_of_origin (the text), and nothing
// else: no merch row, translations, media, tags, prices, development block or SKU re-mint (the SKU
// carries no country segment). A released card is entity.ErrTechCardReleased, a stale version
// entity.ErrTechCardConflict, an absent colourway sql.ErrNoRows — same as UpdateColorway.
//
// The text is the dictionary's display name when that name resolves back to the same code
// (entity.ResolveSeededCountryISO2), otherwise the code itself — which is what a full UpdateColorway
// stores there. A full save re-derives country_code from this text, so a name that does not round-trip
// (the seed still carries placeholder names such as «Uae») would silently clear the code on the next one.
func (s *Store) UpdateColorwayCountry(ctx context.Context, colorwayID, expectedVersion int, countryCode string) (int, error) {
	var newLockVersion int
	err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		cur, err := storeutil.QueryNamedOne[struct {
			StyleID     int `db:"style_id"`
			LockVersion int `db:"lock_version"`
		}](ctx, rep.DB(),
			`SELECT p.style_id, t.lock_version
			 FROM product p JOIN tech_card t ON t.id = p.style_id WHERE p.id = :id`,
			map[string]any{"id": colorwayID})
		if err != nil {
			return err // sql.ErrNoRows -> NOT_FOUND upstream
		}
		if err := storeutil.RequireMutableTechCard(ctx, rep.DB(), cur.StyleID); err != nil {
			return err
		}
		if cur.LockVersion != expectedVersion {
			return entity.ErrTechCardConflict
		}
		country, err := storeutil.QueryNamedOne[struct {
			Code        string `db:"code"`
			DisplayName string `db:"display_name"`
		}](ctx, rep.DB(), `SELECT code, display_name FROM country WHERE code = :code`,
			map[string]any{"code": countryCode})
		if errors.Is(err, sql.ErrNoRows) {
			return entity.NewFieldViolation("country_code", "unknown_country", countryCode,
				"send an ISO 3166-1 alpha-2 code from the country dictionary")
		}
		if err != nil {
			return fmt.Errorf("can't read country %q: %w", countryCode, err)
		}
		text := country.Code
		if iso2, ok := entity.ResolveSeededCountryISO2(country.DisplayName); ok && iso2 == country.Code {
			text = country.DisplayName
		}
		if _, err := storeutil.ExecNamedRows(ctx, rep.DB(),
			`UPDATE product SET country_code = :code, country_of_origin = :text WHERE id = :id`,
			map[string]any{"code": country.Code, "text": text, "id": colorwayID}); err != nil {
			return fmt.Errorf("can't update colourway %d country: %w", colorwayID, err)
		}
		rows, err := storeutil.ExecNamedRows(ctx, rep.DB(),
			`UPDATE tech_card SET lock_version = lock_version + 1 WHERE id = :id AND lock_version = :expected`,
			map[string]any{"id": cur.StyleID, "expected": expectedVersion})
		if err != nil {
			return fmt.Errorf("bump colourway %d lock: %w", colorwayID, err)
		}
		if rows == 0 {
			return entity.ErrTechCardConflict
		}
		newLockVersion = expectedVersion + 1
		return nil
	})
	if err != nil {
		return 0, err
	}
	return newLockVersion, nil
}
