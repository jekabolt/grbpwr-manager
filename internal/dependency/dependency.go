package dependency

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"time"

	bq "github.com/jekabolt/grbpwr-manager/internal/analytics/bigquery"
	"github.com/jekabolt/grbpwr-manager/internal/analytics/ga4"
	"github.com/jekabolt/grbpwr-manager/internal/circuitbreaker"
	"github.com/jekabolt/grbpwr-manager/internal/dto"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/openapi/gen/resend"
	pb_common "github.com/jekabolt/grbpwr-manager/proto/gen/common"
	"github.com/jmoiron/sqlx"
	"github.com/shopspring/decimal"
	"github.com/stripe/stripe-go/v79"
)

//go:generate mockery --log-level=warn
type (
	ContextStore interface {
		Tx(ctx context.Context, fn func(ctx context.Context, store Repository) error) error
	}
	Products interface {
		ContextStore
		// CreateColorway creates a DRAFT colourway attached to an existing style (R2/R4 write
		// decomposition): colourway-owned data only (merch row, translations, media, tags, prices), no
		// style facts, variants or size chart. sql.ErrNoRows when the style is absent. T45: the SKU
		// colour token is minted here (immutable, unique per style) — or restored verbatim from an
		// archive (ColorwayInsert.RestoreSkuColorToken), entity.ErrColorwaySkuTokenTaken when the style
		// holds it; color_code is only the dictionary family, and a second colourway of one family is
		// entity.ErrColorwayFamilyTaken only while uniq_product_style_color stands (until migration
		// 0377). Both are entity.ErrColorwayColorExists. Returns the colourway id.
		CreateColorway(ctx context.Context, styleID int, prd *entity.ColorwayInsert, mediaIDs []int, tags []entity.ColorwayTagInsert, prices []entity.ColorwayPriceInsert, dev *entity.ColorwayDevelopmentPatch) (int, error)
		// UpdateColorway patches a colourway's own fields under an optimistic guard on the shared
		// tech_card.lock_version (entity.ErrTechCardConflict on a stale value; sql.ErrNoRows when absent).
		// Never touches style facts, variants, stock or the chart. Returns the new shared lock_version.
		UpdateColorway(ctx context.Context, colorwayID, expectedVersion int, prd *entity.ColorwayInsert, mediaIDs []int, tags []entity.ColorwayTagInsert, prices []entity.ColorwayPriceInsert, dev *entity.ColorwayDevelopmentPatch) (int, error)
		// UpdateColorwayCountry writes a colourway's country of origin alone (country_code + the
		// country_of_origin text) under the same guard as UpdateColorway (labels rework D-02). An ISO-2
		// code absent from the country dictionary is a field violation on country_code. Returns the new
		// shared lock_version.
		UpdateColorwayCountry(ctx context.Context, colorwayID, expectedVersion int, countryCode string) (int, error)
		// LabDipRoundsByStyleID returns the lab-dip round journal of every colourway of a style,
		// grouped by colourway id and oldest first (one query for the whole style).
		LabDipRoundsByStyleID(ctx context.Context, styleID int) (map[int][]entity.ColorwayLabDipRound, error)
		// UpdateStyle is the sole writer of a style's catalogue facts (R4/§14.7), optimistically locked on
		// the shared tech_card.lock_version. A SKU-fact (season) change re-mints unfrozen siblings, or is
		// refused (entity.ErrStyleFrozenSiblings) if any sibling is SKU-frozen. Returns the new lock_version.
		UpdateStyle(ctx context.Context, styleID, expectedLockVersion int, patch entity.StylePatch, fields []string) (int, error)
		// AddProduct is the legacy coupled create, retained as a store-level test fixture (no RPC surface
		// after UpsertColorway was decomposed).
		AddProduct(ctx context.Context, prd *entity.ColorwayNew) (int, error)
		// UpdateProduct is the legacy coupled update, retained as a store-level test fixture.
		UpdateProduct(ctx context.Context, prd *entity.ColorwayNew, id int) error
		// AssignPrimaryTechCardIfUnset makes techCardID the primary (authoritative-for-costing)
		// card of each given product that has no primary yet. Empty ids is a no-op.
		AssignPrimaryTechCardIfUnset(ctx context.Context, techCardID int, productIDs []int) error
		// SeedProductsCostPriceFromTechCard writes cost as the tech-card-sourced cost of every
		// product whose primary card is techCardID (and cost is not manual, and the card links
		// it), never overwriting a manual cost. Returns the number of products updated.
		SeedProductsCostPriceFromTechCard(ctx context.Context, techCardID int, cost decimal.Decimal) (int64, error)
		// SeedProductCostFromTechCard atomically writes one colourway's price + breakdown only while
		// the source tech-card version and product provenance/ownership still match the observed read.
		SeedProductCostFromTechCard(ctx context.Context, productID, techCardID, techCardLockVersion int,
			cost decimal.Decimal, breakdown sql.NullString) (bool, error)
		// SeedProductsCostBreakdownFromTechCard writes the per-unit COGS decomposition JSON onto the
		// same (primary, non-manual) products as SeedProductsCostPriceFromTechCard, so cost_price and
		// cost_breakdown stay in sync; a NULL breakdown clears any stale one. Returns rows updated.
		SeedProductsCostBreakdownFromTechCard(ctx context.Context, techCardID int, breakdown sql.NullString) (int64, error)
		// ForceSetProductCostPriceFromTechCard writes cost as the tech-card-sourced cost of one
		// product, overriding any manual value (explicit SyncProductCostFromTechCard action).
		ForceSetProductCostPriceFromTechCard(ctx context.Context, productID, techCardID int, cost decimal.Decimal) error
		// ReceiveProductionStock increments a product's per-size stock from a production run's
		// received quantities, recording each change with the production_received source. Runs on
		// the caller's connection (no new transaction) so it composes into ReceiveProductionRun.
		// Returns the committed per-size transitions (locked before/after) so the API layer can
		// fire the stock-write contract's storefront side effects (ISR, waitlist notify).
		ReceiveProductionStock(ctx context.Context, productID int, perSize map[int]int, runID int, username, grade string) ([]entity.StockTransition, error)
		// SetProductCostPriceFromProductionRun writes cost (base) as the production-run-sourced
		// cost_price of a product, recording provenance (source + run id + timestamp) and clearing
		// the tech-card cost_breakdown. A manually set cost is never overwritten — the returned bool
		// is false for such a product (the receipt itself still succeeds).
		SetProductCostPriceFromProductionRun(ctx context.Context, productID, runID int, cost decimal.Decimal) (bool, error)
		// ReverseProductionStock is the receive mirror (Phase 6): it takes a reversed receipt's
		// good units back OUT of per-size stock on the caller's connection, journalling each
		// decrement with the production_reversed source. Never writes below zero — short variants
		// come back in the list (with ANY shortfall the caller aborts its transaction).
		ReverseProductionStock(ctx context.Context, productID int, perSize map[int]int, receiptID int, username, reason, grade string) ([]entity.ProductionRunReversalShortfallItem, error)
		// ClearProductCostPriceClaimOfRun rolls a product's cost_price back off a reversed run's
		// claim: to the tech-card estimate when one is computable, to NULL otherwise. Only a cost
		// the run actually claims is touched (returned bool false = superseded, left alone).
		ClearProductCostPriceClaimOfRun(ctx context.Context, productID, runID, techCardID int, est entity.ProductCostReseed) (bool, error)
		// SetPrimaryTechCard repoints a product's authoritative-for-costing card.
		SetPrimaryTechCard(ctx context.Context, productID, techCardID int) error
		// GetProductCostInfo returns a product's confidential COGS/provenance fields (admin only).
		GetProductCostInfo(ctx context.Context, id int) (*entity.ColorwayCostInfo, error)
		// SetProductCustoms sets a product's international-shipping customs data (HS code, ISO-3
		// origin, declared description); GetProductCustoms reads it back.
		SetProductCustoms(ctx context.Context, productID int, customs entity.ColorwayCustoms) error
		GetProductCustoms(ctx context.Context, productID int) (*entity.ColorwayCustoms, error)
		// IsProductLinkedToTechCard reports whether a product is currently linked to the card.
		IsProductLinkedToTechCard(ctx context.Context, productID, techCardID int) (bool, error)
		// GetProductsPaged returns a paged list of products based on provided parameters. statuses is the
		// ADMIN-only lifecycle-status filter (empty = ACTIVE-only default) and is honoured only on the admin
		// path (showHidden=true); the storefront path (showHidden=false) ignores it and returns ACTIVE-only
		// with tier gating. Tier gating is storefront-only and is never applied when showHidden=true.
		GetProductsPaged(ctx context.Context, limit int, offset int, sortFactors []entity.SortFactor, orderFactor entity.OrderFactor, filterConditions *entity.FilterConditions, statuses []entity.ColorwayStatus, showHidden bool) ([]entity.Colorway, int, error)
		// GetProductsByIds returns a list of products by their IDs.
		GetProductsByIds(ctx context.Context, ids []int) ([]entity.Colorway, error)
		// GetProductsByTag returns a list of products by their tag.
		GetProductsByTag(ctx context.Context, tag string) ([]entity.Colorway, error)
		// GetLowStockProducts returns visible products with total stock in (0, threshold], ordered by ascending stock.
		GetLowStockProducts(ctx context.Context, threshold int, limit int) ([]entity.Colorway, error)
		// GetProductByIdShowHidden returns a product by its ID no matter hidden they or not (admin read).
		// includeArchived additionally allows an ARCHIVED colourway to be returned read-only (admin detail);
		// when false it keeps excluding ARCHIVED. Must only ever be called with includeArchived=true from an
		// admin surface — the storefront uses GetProductByIdNoHidden/GetProductBySKU.
		GetProductByIdShowHidden(ctx context.Context, id int, includeArchived bool) (*entity.ColorwayFull, error)
		// GetVariantByID returns a variant (product_size) by its stable id, sql.ErrNoRows if absent
		// (variant addressing never implicitly creates a variant, R2/p012).
		GetVariantByID(ctx context.Context, variantID int) (entity.Variant, error)
		// GetVariantBySKU returns a variant (product_size) by its public variant SKU, sql.ErrNoRows if
		// absent (storefront NotifyMe resolve, R2/R3/p013).
		GetVariantBySKU(ctx context.Context, variantSKU string) (entity.Variant, error)
		// CreateVariant adds a new variant (size) to a colourway at zero stock, ACTIVE, minting its
		// variant SKU (R2). Rejects an absent (sql.ErrNoRows) or archived colourway and a duplicate size.
		CreateVariant(ctx context.Context, colorwayID, sizeID int) (entity.Variant, error)
		// SetVariantStatus applies a lifecycle status to a variant under an optimistic guard (R2:
		// archive-not-delete). Returns sql.ErrNoRows if the variant is absent; size_id/SKU are immutable.
		SetVariantStatus(ctx context.Context, variantID int, target entity.VariantStatus) (entity.Variant, error)
		// ListVariantSeconds returns a colourway's B-grade (seconds) variants with their manual price
		// lists (0251) — the admin's only read surface for seconds stock.
		ListVariantSeconds(ctx context.Context, productID int) ([]entity.SecondsVariant, error)
		// SetVariantPrice atomically replaces a B-grade variant's manual price set (0251); empty clears
		// (fail-closed unsellable). entity.ErrVariantPriceNotSeconds for grade 'A', sql.ErrNoRows if absent.
		SetVariantPrice(ctx context.Context, variantID int, prices []entity.ColorwayPriceInsert) error
		// RelinkDraftColorway moves a DRAFT colourway onto a different style (R4), guarded on both sides'
		// shared lock_version, re-minting its SKU. entity.ErrColorwayNotDraft if not draft,
		// entity.ErrTechCardConflict on a stale version, sql.ErrNoRows if colourway/target style absent,
		// entity.ErrColorwayHasDesignRows when the source style's design band still names the colourway.
		RelinkDraftColorway(ctx context.Context, colorwayID, targetStyleID, expectedColorwayVersion, expectedTargetStyleVersion int) error
		// GetProductByIdNoHidden returns a product by its ID, excluding hidden products.
		GetProductByIdNoHidden(ctx context.Context, id int) (*entity.ColorwayFull, error)
		// GetProductBySKU returns a product by its base SKU (public resolve key), excluding hidden.
		GetProductBySKU(ctx context.Context, sku string) (*entity.ColorwayFull, error)
		// DeleteProductById deletes a product by its ID.
		DeleteProductById(ctx context.Context, id int) error
		// PublishColorway transitions a colourway DRAFT->ACTIVE (R6), enforcing the sellable
		// preconditions and an optimistic guard on the current lifecycle_status.
		PublishColorway(ctx context.Context, colorwayID int) error
		// HideColorway transitions ACTIVE->HIDDEN (kept admin-visible, off the storefront).
		HideColorway(ctx context.Context, colorwayID int) error
		// UnhideColorway transitions HIDDEN->ACTIVE (back onto the storefront).
		UnhideColorway(ctx context.Context, colorwayID int) error
		// ArchiveColorway transitions ACTIVE|HIDDEN->ARCHIVED and stamps the archival audit.
		ArchiveColorway(ctx context.Context, colorwayID int) error
		// EvaluateColorwayDeletion answers "may this colourway be deleted outright" WITHOUT changing
		// anything — the confirmation dialog's read. The verdict carries the blockers, the cascade
		// (what dies with it) and the SET NULL orphans (what survives and loses its colourway).
		// sql.ErrNoRows when the colourway is absent.
		EvaluateColorwayDeletion(ctx context.Context, colorwayID int) (*entity.ColorwayDeletionVerdict, error)
		// DeleteColorway physically removes a colourway that was never sold, never produced, sits in
		// no lay and holds no stock (the narrow hole in archive-not-delete, R6/R9). It re-evaluates the
		// SAME predicate INSIDE the transaction and returns entity.ErrColorwayNotDeletable — with the
		// verdict alongside — when it no longer holds. On success the verdict describes what was just
		// removed and orphaned (counted before the DELETE).
		DeleteColorway(ctx context.Context, colorwayID int) (*entity.ColorwayDeletionVerdict, error)
		// TransitionColorwayToHidden moves a colourway to HIDDEN via the single legal edge from its current
		// state: hide (ACTIVE->HIDDEN) or restore/unarchive (ARCHIVED->HIDDEN, clearing the deleted_at
		// tombstone). Any other source state is rejected by the entity state machine (fail-closed).
		TransitionColorwayToHidden(ctx context.Context, colorwayID int) error
		// ReduceStockForProductSizes reduces the stock for a product by its ID.
		// When history is not nil, records each change to product_stock_change_history.
		ReduceStockForProductSizes(ctx context.Context, items []entity.OrderItemInsert, history *entity.StockHistoryParams) error
		// RestoreStockForProductSizes restores the stock for a product by its ID.
		// When history is not nil, records each change to product_stock_change_history.
		RestoreStockForProductSizes(ctx context.Context, items []entity.OrderItemInsert, history *entity.StockHistoryParams) error
		// RestoreStockForProductSizesSeconds restocks a refund's returned units into the product's
		// B-GRADE variant (seconds disposition, Phase 8) — created on first touch, zero carried cost.
		RestoreStockForProductSizesSeconds(ctx context.Context, items []entity.OrderItemInsert, history *entity.StockHistoryParams) error
		// UpdateProductSizeStock adds a new available size for a product.
		UpdateProductSizeStock(ctx context.Context, productId int, sizeId int, quantity int) error
		// UpdateProductSizeStockWithHistory applies a stock change (mode Set=absolute, Adjust=signed
		// delta) and records history atomically under a row lock, returning the committed before/after.
		UpdateProductSizeStockWithHistory(ctx context.Context, productId int, sizeId int, mode entity.StockUpdateMode, amount int, reason string, comment string) (before decimal.Decimal, after decimal.Decimal, err error)
		// GetProductSizeStock gets the current stock quantity for a specific product/size combination.
		GetProductSizeStock(ctx context.Context, productId int, sizeId int) (decimal.Decimal, bool, error)
		// AddToWaitlist adds an email to the waitlist for a specific product/size combination.
		AddToWaitlist(ctx context.Context, productId int, sizeId int, email string) error
		// GetWaitlistEntriesByProductSize retrieves all waitlist entries for a specific product/size combination.
		GetWaitlistEntriesByProductSize(ctx context.Context, productId int, sizeId int) ([]entity.WaitlistEntry, error)
		// RemoveFromWaitlist removes a specific waitlist entry.
		RemoveFromWaitlist(ctx context.Context, productId int, sizeId int, email string) error
		// RemoveFromWaitlistBatch removes all waitlist entries for a specific product/size combination.
		RemoveFromWaitlistBatch(ctx context.Context, productId int, sizeId int) error
		// GetWaitlistEntriesWithBuyerNames retrieves waitlist entries with buyer names in a single query.
		GetWaitlistEntriesWithBuyerNames(ctx context.Context, productId int, sizeId int) ([]entity.WaitlistEntryWithBuyer, error)
		// ListWaitlist is the admin read over the waitlist (Phase 9): optional product filter,
		// newest first, capped pagination. CountWaitlistForProduct is the per-colourway counter.
		ListWaitlist(ctx context.Context, productId *int, limit, offset int) ([]entity.WaitlistEntryWithBuyer, int, error)
		CountWaitlistForProduct(ctx context.Context, productId int) (int, error)
		// RecordStockChange inserts stock change history entries.
		RecordStockChange(ctx context.Context, entries []entity.StockChangeInsert) error
		// GetStockChangeHistory returns paginated stock change history with optional filters.
		GetStockChangeHistory(ctx context.Context, productId, sizeId *int, dateFrom, dateTo *time.Time, source string, limit, offset int, orderFactor entity.OrderFactor) ([]entity.StockChange, int, error)
		// GetStockChanges returns simplified stock changes for reporting API.
		// GetStockChanges reads the stock journal; productionRunID (Phase 8) narrows to one run's
		// whole reference family (the run itself + its receipts).
		GetStockChanges(ctx context.Context, dateFrom, dateTo time.Time, productId *int, sizeId *int, source string, productionRunID *int, limit, offset int, sortByDirection entity.StockAdjustmentDirection, orderFactor entity.OrderFactor) ([]entity.StockChangeRow, int, error)
	}
	Hero interface {
		RefreshHero(ctx context.Context) error
		SetHero(ctx context.Context, hfi entity.HeroFullInsert) error
		GetHero(ctx context.Context) (*entity.HeroFullWithTranslations, error)
	}

	Campaigns interface {
		UpsertEmailCampaign(ctx context.Context, id int, campaign *entity.EmailCampaignInsert) (int, error)
		GetEmailCampaignByID(ctx context.Context, id int) (*entity.EmailCampaignFull, error)
		ListEmailCampaignsPaged(ctx context.Context, limit, offset int, status entity.EmailCampaignStatus, topic entity.EmailCampaignTopic) ([]entity.EmailCampaignFull, int, error)
		DeleteEmailCampaign(ctx context.Context, id int) error
		UpsertEmailSegment(ctx context.Context, id int, segment *entity.EmailSegment) (int, error)
		GetEmailSegmentByID(ctx context.Context, id int) (*entity.EmailSegment, error)
		ListEmailSegments(ctx context.Context) ([]entity.EmailSegment, error)
		DeleteEmailSegment(ctx context.Context, id int) error
		RefreshMarketingAggregate(ctx context.Context) (int64, error)
		PreviewSegmentCount(ctx context.Context, pred entity.SegmentPredicate) (int, error)
		SaveSegmentCount(ctx context.Context, segmentID, count int) error
		ScheduleEmailCampaign(ctx context.Context, campaignID int, at time.Time) error
		SendEmailCampaignNow(ctx context.Context, campaignID int) error
		PauseEmailCampaign(ctx context.Context, campaignID int, dispatchError *string) error
		ResumeEmailCampaign(ctx context.Context, campaignID int) error
		CancelEmailCampaign(ctx context.Context, campaignID int) error
		PromoteDueEmailCampaign(ctx context.Context) (int, error)
		PromoteEmailCampaignABWinners(ctx context.Context, selectWinner entity.EmailCampaignABWinnerSelector) (int, error)
		AdvanceEmailCampaignFanout(ctx context.Context, pageSize int, assign entity.EmailCampaignVariantAssigner) (*entity.EmailCampaignFanoutPageResult, error)
		ClaimEmailCampaignBatch(ctx context.Context, batchSize int, lease time.Duration) (*entity.EmailCampaignBatch, error)
		SaveEmailCampaignRecipientPayload(ctx context.Context, recipientID uint64, batchID, claimToken, unsubscribeURL string, payloadSHA256 []byte) error
		VerifyEmailCampaignRecipientPayload(ctx context.Context, recipientID uint64, payloadSHA256 []byte) (bool, error)
		MarkEmailCampaignBatchProviderAttempt(ctx context.Context, batchID, claimToken string) error
		ReleaseEmailCampaignBatch(ctx context.Context, batchID, claimToken string, nextAttemptAt *time.Time, errorCode, lastError *string) error
		CompleteEmailCampaignBatch(ctx context.Context, batchID, claimToken string, status entity.EmailCampaignRecipientStatus, errorCode string, lastError *string) error
		RecordEmailCampaignBatchAccepted(ctx context.Context, batchID, claimToken string, providerIDs []string) error
		QuarantineEmailCampaignRecipient(ctx context.Context, recipientID uint64, batchID, claimToken, errorCode, message string) error
		PutEmailCampaignRenderSnapshot(ctx context.Context, snapshot entity.EmailCampaignRenderSnapshot) error
		GetEmailCampaignRenderSnapshot(ctx context.Context, campaignID, variantID, languageID int) (*entity.EmailCampaignRenderSnapshot, error)
		FinalizeEmailCampaigns(ctx context.Context) (int64, error)
		GetEmailCampaignDispatchStatus(ctx context.Context, campaignID int) (*entity.EmailCampaignDispatchStatus, error)
		GetEmailCampaignRecipients(ctx context.Context, campaignID int, afterID uint64, limit int) (*entity.EmailCampaignRecipientPage, error)
		RecordRecipientEngagement(ctx context.Context, resendEmailID string, kind entity.EmailCampaignEngagementKind, at time.Time) error
		GetCampaignMetrics(ctx context.Context, campaignID int) (entity.CampaignMetrics, error)
	}

	Mail interface {
		AddMail(ctx context.Context, ser *entity.SendEmailRequest) (int, error)
		// GetAllUnsent returns unsent rows. withError false limits to worker-eligible rows (attempts and next_retry_at).
		// Rows whose to_email is in email_suppression are always excluded.
		GetAllUnsent(ctx context.Context, withError bool, maxSendAttempts int, nowUTC time.Time) ([]entity.SendEmailRequest, error)
		UpdateSent(ctx context.Context, id int) error
		// ClearNextRetryAt clears next_retry_at on an unsent row (e.g. after inline send failed) so the worker can retry.
		ClearNextRetryAt(ctx context.Context, id int) error
		ScheduleSendRetry(ctx context.Context, id int, errMsg string, nextRetryAt time.Time) error
		MarkSendDead(ctx context.Context, id int, errMsg string, maxSendAttempts int) error
		// ClaimUnsent leases up to q.Limit worker-eligible rows to q.Token (SELECT … FOR UPDATE SKIP
		// LOCKED; next_retry_at becomes the lease end), so two instances never send the same row.
		ClaimUnsent(ctx context.Context, q entity.MailClaim) ([]entity.SendEmailRequest, error)
		// ReleaseClaims returns rows still leased to token to the queue without counting an attempt.
		ReleaseClaims(ctx context.Context, ids []int, token string) error
		// MarkMailDispatched records, just before the provider call, that the worker holding token
		// offers the row (first_dispatch_at, dispatch_count) under idempotency key key, which is stored
		// when the row has none yet (a row of an older binary) and never changed once stored;
		// entity.ErrMailClaimLost when the lease is gone.
		MarkMailDispatched(ctx context.Context, id int, token, key string, now time.Time) error
		// SettleMail records a claimed row's outcome (sent, retry, dead, quarantined) while the row is
		// still leased to q.Token; entity.ErrMailClaimLost otherwise.
		SettleMail(ctx context.Context, q entity.MailSettle) error
		// ProviderMailRecipient is the recipient of row id when the provider accepted it under
		// providerID, else "".
		ProviderMailRecipient(ctx context.Context, id int, providerID string) (string, error)
		// MailOwnersDue lists up to limit sent rows whose owner still waits to be recorded
		// (owner_pending_at); ClearMailOwnerDue drops that mark once it is recorded.
		MailOwnersDue(ctx context.Context, limit int) ([]entity.MailOwnerDue, error)
		ClearMailOwnerDue(ctx context.Context, id int) error
		// QuarantineOutside quarantines every unsent row the team-shop lane must never send
		// (entity.MailCutover) and returns how many it caught.
		QuarantineOutside(ctx context.Context, rule entity.MailCutover) (int64, error)
		// AddSuppression adds an email address to the suppression list. Idempotent.
		AddSuppression(ctx context.Context, email string, reason entity.SuppressionReason) error
		// IsSuppressed returns true if the address is on the suppression list.
		IsSuppressed(ctx context.Context, email string) (bool, error)
		// IncrementEmailMetric atomically increments a counter in email_daily_metrics for the given date.
		// metricType must be one of: "sent", "delivered", "bounced", "opened", "clicked".
		IncrementEmailMetric(ctx context.Context, metricType string, date time.Time) error
		// GetEmailMetrics returns daily email metric rows for a date range (inclusive).
		GetEmailMetrics(ctx context.Context, from, to time.Time) ([]entity.EmailDailyMetrics, error)
	}

	Order interface {
		CreateOrder(ctx context.Context, orderNew *entity.OrderNew, receivePromo bool, expiredAt time.Time) (*entity.Order, bool, error)
		CreateCustomOrder(ctx context.Context, orderNew *entity.OrderNew) (*entity.Order, error)
		ValidateOrderItemsInsert(ctx context.Context, items []entity.OrderItemInsert, currency string) (*entity.OrderItemValidation, error)
		ValidateOrderItemsInsertWithReservation(ctx context.Context, items []entity.OrderItemInsert, currency string, sessionID string) (*entity.OrderItemValidation, error)
		ValidateOrderByUUID(ctx context.Context, orderUUID string) (*entity.OrderFull, error)
		InsertFiatInvoice(ctx context.Context, orderUUID string, clientSecret string, pm entity.PaymentMethod, expiredAt time.Time) (*entity.OrderFull, error)
		AssociatePaymentIntentWithOrder(ctx context.Context, orderUUID string, paymentIntentId string) error
		UpdateTotalPaymentCurrency(ctx context.Context, orderUUID string, tapc decimal.Decimal) error
		UpdateSettledBaseAndFee(ctx context.Context, orderUUID string, settledBase, paymentFee decimal.Decimal) error
		UpdatePaymentStripeDetails(ctx context.Context, orderUUID string, d entity.StripePaymentDetails) error
		SetTrackingNumber(ctx context.Context, orderUUID string, trackingCode string) (*entity.OrderBuyerShipment, error)
		SetShipmentActualCost(ctx context.Context, orderUUID string, actualCost, returnShippingCost decimal.NullDecimal) error
		// SetShipmentLabel persists the carrier-generated shipping-label fields (Sendcloud)
		// on an order's shipment; the tracking code and Shipped transition are written by
		// SetTrackingNumber. GetOrderParcelItems returns each line's packaging weight/box (joined
		// from the product's primary tech card) to pre-fill the label parcel with a manual override.
		SetShipmentLabel(ctx context.Context, orderUUID string, label entity.ShipmentLabel) error
		GetOrderParcelItems(ctx context.Context, orderID int) ([]entity.OrderItemParcel, error)
		// VoidShipmentLabel clears a generated label + tracking and reverts Shipped->Confirmed so
		// the order can be re-shipped (the carrier-side cancel is done by the caller first).
		VoidShipmentLabel(ctx context.Context, orderUUID string) error
		GetOrderById(ctx context.Context, orderID int) (*entity.OrderFull, error)
		GetPaymentByOrderUUID(ctx context.Context, orderUUID string) (*entity.Payment, error)
		GetOrderFullByUUID(ctx context.Context, orderUUID string) (*entity.OrderFull, error)
		GetOrderByUUIDAndEmail(ctx context.Context, orderUUID string, email string) (*entity.OrderFull, error)
		GetOrderByUUID(ctx context.Context, orderUUID string) (*entity.Order, error)
		GetOrderByPaymentIntentId(ctx context.Context, paymentIntentId string) (*entity.OrderFull, error)
		GetOrdersByStatusAndPaymentTypePaged(ctx context.Context, email string, orderUUID string, statusId, paymentMethodId, orderId, lim int, off int, of entity.OrderFactor) ([]entity.Order, int, error)
		GetOrdersOverview(ctx context.Context, todayStart time.Time) (*entity.OrdersOverview, error)
		GetAwaitingPaymentsByPaymentType(ctx context.Context, pmn ...entity.PaymentMethodName) ([]entity.PaymentOrderUUID, error)
		ExpireOrderPayment(ctx context.Context, orderUUID string) (*entity.Payment, error)
		OrderPaymentDone(ctx context.Context, orderUUID string, p *entity.Payment) (wasUpdated bool, err error)
		RefundOrder(ctx context.Context, orderUUID string, orderItemIDs []int32, reason, reasonCode string, refundShipping bool, disposition string) error
		DeliveredOrder(ctx context.Context, orderUUID string) error
		// DeliverOrderWithSource marks an order delivered attributed to changedBy/notes and
		// reports whether this call performed the transition (used by the delivery-sync worker
		// and AfterShip webhook to send the delivered email at most once).
		DeliverOrderWithSource(ctx context.Context, orderUUID, changedBy, notes string) (bool, error)
		CancelOrder(ctx context.Context, orderUUID string) error
		GetStuckPlacedOrders(ctx context.Context, olderThan time.Time) ([]entity.Order, error)
		GetExpiredAwaitingPaymentOrders(ctx context.Context, now time.Time) ([]entity.Order, error)
		// CountBusyCardOrders counts card orders awaiting a payment or a refund, or paid since paidSince (X18-L3).
		CountBusyCardOrders(ctx context.Context, paidSince time.Time) (int, error)
		// GetShippedOrdersForDeliverySync returns Shipped orders with a shipping_date for the
		// delivery-sync worker (AfterShip poll + timer safety net).
		GetShippedOrdersForDeliverySync(ctx context.Context) ([]entity.ShipmentToAutoDeliver, error)
		// GetOrderUUIDByTrackingCode resolves an AfterShip delivery event to an order UUID.
		GetOrderUUIDByTrackingCode(ctx context.Context, trackingCode string) (string, error)
		CancelOrderByUser(ctx context.Context, orderUUID string, email string, reason string) (*entity.OrderFull, error)
		SetOrderStatusToPendingReturn(ctx context.Context, orderUUID string, changedBy string) error
		AddOrderComment(ctx context.Context, orderUUID string, comment string) error
		AddOrderThreadComment(ctx context.Context, orderUUID, author, body string) (*entity.OrderComment, error)
		ListOrderComments(ctx context.Context, orderUUID string) ([]entity.OrderComment, error)
		// Reviews (internal statistics)
		AddOrderReview(ctx context.Context, orderUUID string, email string, orderReview *entity.OrderReviewInsert, itemReviews []entity.OrderItemReviewInsert) error
		GetOrderReviewsPaged(ctx context.Context, limit, offset int, orderFactor entity.OrderFactor) ([]entity.OrderReviewFull, int, error)
		DeleteOrderReview(ctx context.Context, orderId int) error
		GetProductReviewsPaged(ctx context.Context, productId int, limit, offset int, orderFactor entity.OrderFactor) ([]entity.OrderItemReview, int, error)
		GetOrderReviewByUUID(ctx context.Context, orderUUID string) (*entity.OrderReviewFull, error)
		// ListOrdersFullByBuyerEmailPaged returns orders where buyer email matches, newest first, with total count.
		ListOrdersFullByBuyerEmailPaged(ctx context.Context, email string, limit, offset int) ([]entity.OrderFull, int, error)
	}

	// RecipientLanguage is the narrow read the mailer uses to resolve a recipient's email
	// language. Satisfied by StorefrontAccount.
	RecipientLanguage interface {
		GetRecipientLanguage(ctx context.Context, email string) (emailLang, defaultLang string, err error)
	}

	// StorefrontAccount handles customer account login, sessions, and saved addresses.
	StorefrontAccount interface {
		InsertLoginChallenge(ctx context.Context, email, otpHash, magicHash string, expiresAt time.Time) error
		ConsumeLoginChallengeOTP(ctx context.Context, email, otpPlain, otpPepper string) (string, error)
		ConsumeLoginChallengeMagic(ctx context.Context, magicPlain, magicPepper string) (string, error)
		GetOrCreateAccountByEmail(ctx context.Context, email string) (*entity.StorefrontAccount, error)
		GetAccountByEmail(ctx context.Context, email string) (*entity.StorefrontAccount, error)
		// GetRecipientLanguage returns (email_language, default_language) for the account with
		// this email — both empty when unset or absent. Used by the mailer's language resolver.
		GetRecipientLanguage(ctx context.Context, email string) (emailLang, defaultLang string, err error)
		UpdateAccountProfile(ctx context.Context, email string, firstName, lastName string, birthDate sql.NullTime, shoppingPreference entity.StorefrontShoppingPreference, phone sql.NullString, subscribeNewsletter, subscribeNewArrivals, subscribeEvents bool, defaultCountry, defaultLanguage, emailLanguage sql.NullString) error
		InsertRefreshToken(ctx context.Context, accountID int, tokenHash, familyID string, expiresAt time.Time) (int64, error)
		// RotateRefreshToken validates the current refresh token, revokes it, inserts a new one in the same family, and returns the new raw token and account email.
		RotateRefreshToken(ctx context.Context, rawRefresh, refreshPepper string, refreshTTL time.Duration, now time.Time) (newRaw string, accountEmail string, err error)
		// RevokeRefreshTokenFamilyByRawTokenForAccount revokes every refresh token in the family identified by rawRefresh, scoped to accountID.
		RevokeRefreshTokenFamilyByRawTokenForAccount(ctx context.Context, rawRefresh, refreshPepper string, accountID int) error
		// RevokeAllRefreshTokensForAccount revokes all refresh tokens for the account (logout all devices).
		RevokeAllRefreshTokensForAccount(ctx context.Context, accountID int) error
		InsertJtiDenylist(ctx context.Context, jti string, accountID int, expiresAt time.Time) error
		IsJtiDenylisted(ctx context.Context, jti string) (bool, error)
		CleanupExpiredJtiDenylist(ctx context.Context) (int64, error)
		CleanupExpiredLoginChallenges(ctx context.Context) (int64, error)
		CleanupExpiredRefreshTokens(ctx context.Context) (int64, error)
		ListSavedAddresses(ctx context.Context, accountID int) ([]entity.StorefrontSavedAddress, error)
		AddSavedAddress(ctx context.Context, accountID int, ins *entity.StorefrontSavedAddressInsert) (int, error)
		UpdateSavedAddress(ctx context.Context, accountID int, id int, ins *entity.StorefrontSavedAddressInsert) error
		DeleteSavedAddress(ctx context.Context, accountID int, id int) error
		SetDefaultSavedAddress(ctx context.Context, accountID int, id int) error
	}

	// Membership handles loyalty tier state, qualifying-spend, tier config,
	// audit history, account lifecycle (soft-delete / erasure), and hacker invites.
	Membership interface {
		ComputeQualifyingSpendEUR(ctx context.Context, email string, windowStart time.Time) (decimal.Decimal, error)
		BackfillOrderEURSnapshots(ctx context.Context) (int64, error)
		CountQualifyingOrders(ctx context.Context, email string) (int, error)
		UpsertSpendCache(ctx context.Context, accountID int, amount decimal.Decimal, windowStart, windowEnd time.Time) error
		GetSpendCache(ctx context.Context, accountID int) (*entity.QualifyingSpend, error)
		ListTierConfig(ctx context.Context) ([]entity.TierConfig, error)
		GetTierConfig(ctx context.Context, code int16) (*entity.TierConfig, error)
		UpdateTierConfig(ctx context.Context, upd entity.TierConfigUpdate) error
		ListMembers(ctx context.Context, f entity.MemberListFilter) ([]entity.Member, int, error)
		GetMember(ctx context.Context, accountID int) (*entity.Member, error)
		ApplyTierTransition(ctx context.Context, t entity.TierTransition) error
		ListTierHistory(ctx context.Context, accountID int) ([]entity.TierHistoryEntry, error)
		ListAuditLog(ctx context.Context, f entity.TierAuditFilter) ([]entity.TierHistoryEntry, int, error)
		SetAccountStatus(ctx context.Context, accountID int, st entity.StorefrontAccountStatus) error
		SoftDeleteAccount(ctx context.Context, accountID int) error
		HardEraseAccount(ctx context.Context, accountID int) error
		ListAccountsForDowngradeReview(ctx context.Context, now time.Time) ([]entity.StorefrontAccount, error)
		ListAccountsForDowngradeReminder(ctx context.Context, now time.Time, reminderDays int) ([]entity.StorefrontAccount, error)
		ListAccountsWithBirthday(ctx context.Context, month, day int) ([]entity.StorefrontAccount, error)
		CreateHackerInvite(ctx context.Context, tokenHash string, email sql.NullString, createdBy string, expiresAt time.Time) (int64, error)
		ListHackerInvites(ctx context.Context, activeOnly bool, now time.Time) ([]entity.HackerInvite, error)
		ConsumeHackerInvite(ctx context.Context, tokenHash string, accountID int, now time.Time) (*entity.HackerInvite, error)
		RevokeHackerInvite(ctx context.Context, id int64) error
		ListHackerAccounts(ctx context.Context) ([]entity.Member, error)
	}

	// TODO: invoice to separate interface
	Invoicer interface {
		GetOrderInvoice(ctx context.Context, orderUUID string) (*entity.PaymentInsert, error)
		CancelMonitorPayment(orderUUID string) error
		CheckForTransactions(ctx context.Context, orderUUID string, payment entity.Payment) (*entity.Payment, error)
		ExpirationDuration() time.Duration
		// CreatePreOrderPaymentIntent creates a PaymentIntent before order submission (for card payments)
		CreatePreOrderPaymentIntent(ctx context.Context, amount decimal.Decimal, currency string, country string, idempotencyKey string) (*stripe.PaymentIntent, error)
		// GetOrCreatePreOrderPaymentIntent gets or creates a PaymentIntent for pre-order, with idempotency and rotation.
		// Returns (pi, rotatedKey, err). If rotatedKey != "", client should replace stored key.
		// ErrPaymentAlreadyCompleted when PI was already used for a completed payment.
		GetOrCreatePreOrderPaymentIntent(ctx context.Context, idempotencyKey string, amount decimal.Decimal, currency, country string, cartFingerprint string) (pi *stripe.PaymentIntent, rotatedKey string, err error)
		// UpdatePaymentIntentWithOrder updates an existing PaymentIntent with order details
		UpdatePaymentIntentWithOrder(ctx context.Context, paymentIntentID string, order entity.OrderFull) error
		// UpdatePaymentIntentWithOrderNew updates a PaymentIntent with order data from OrderNew (optimized, no DB query)
		UpdatePaymentIntentWithOrderNew(ctx context.Context, paymentIntentID string, orderUUID string, orderNew *entity.OrderNew) error
		// GetPaymentIntentByID retrieves a PaymentIntent by its ID
		GetPaymentIntentByID(ctx context.Context, paymentIntentID string) (*stripe.PaymentIntent, error)
		// UpdatePaymentIntentAmount updates the amount of an existing PaymentIntent
		UpdatePaymentIntentAmount(ctx context.Context, paymentIntentID string, amount decimal.Decimal, currency string) error
		// StartMonitoringPayment starts monitoring an existing payment
		StartMonitoringPayment(ctx context.Context, orderUUID string, payment entity.Payment)
		// Refund performs a Stripe refund for an order. No-op for non-Stripe payment methods.
		// If amount is nil, performs full refund. Otherwise refunds the specified amount in order currency.
		// idempotencyKey must be derived deterministically from the refund scope so retries and
		// concurrent identical refunds dedupe at Stripe (see stripe.RefundIdempotencyKey).
		Refund(ctx context.Context, payment entity.Payment, orderUUID string, amount *decimal.Decimal, currency string, idempotencyKey string) error
	}

	StripePayment interface {
		CreatePaymentIntent(order entity.OrderFull) (*stripe.PaymentIntent, error)
	}

	Subscribers interface {
		GetActiveSubscribers(ctx context.Context) ([]entity.Subscriber, error)
		UpsertSubscription(ctx context.Context, email string, receivePromo bool) (bool, error)
		IsSubscribed(ctx context.Context, email string) (bool, error)
		GetNewSubscribersCount(ctx context.Context, from, to time.Time) (int, error)
	}

	Inventory interface {
		GetInventoryHealth(ctx context.Context, from, to time.Time, limit int) ([]entity.InventoryHealthRow, error)
		GetSizeRunEfficiency(ctx context.Context, from, to time.Time, limit int) ([]entity.SizeRunEfficiencyRow, error)
		// UpsertInventoryTargets sets per-SKU reorder targets (insert or replace by product+size).
		UpsertInventoryTargets(ctx context.Context, targets []entity.InventoryTargetInsert) error
		// GetSellThroughByDrop rolls each drop cohort (product.collection) into lifetime
		// sell-through totals. from/to are accepted for interface consistency but not applied.
		GetSellThroughByDrop(ctx context.Context, from, to time.Time, limit int) ([]entity.SellThroughByDropRow, error)
	}

	Retention interface {
		GetCohortRetention(ctx context.Context, from, to time.Time) ([]entity.CohortRetentionRow, error)
		GetOrderSequenceMetrics(ctx context.Context, from, to time.Time) ([]entity.OrderSequenceMetric, error)
		GetEntryProducts(ctx context.Context, from, to time.Time, limit int) ([]entity.EntryProductMetric, error)
		GetRevenuePareto(ctx context.Context, from, to time.Time, limit int) ([]entity.RevenueParetoRow, error)
		GetCustomerSpendingCurve(ctx context.Context, from, to time.Time) ([]entity.SpendingCurvePoint, error)
		GetCategoryLoyalty(ctx context.Context, from, to time.Time) ([]entity.CategoryLoyaltyRow, error)
	}

	Analytics interface {
		GetSlowMovers(ctx context.Context, from, to time.Time, limit int) ([]entity.SlowMoverRow, error)
		GetReturnByProduct(ctx context.Context, from, to time.Time, limit int) ([]entity.ReturnByProductRow, error)
		GetReturnBySize(ctx context.Context, from, to time.Time) ([]entity.ReturnBySizeRow, error)
		GetSizeAnalytics(ctx context.Context, from, to time.Time, limit int) ([]entity.SizeAnalyticsRow, error)
		GetDeadStock(ctx context.Context, from, to time.Time, limit int) ([]entity.DeadStockRow, error)
		GetProductTrend(ctx context.Context, from, to time.Time, limit int) ([]entity.ProductTrendRow, error)
	}

	// Metrics aggregates Retention, Inventory, Analytics plus business metrics.
	// Embedding ensures new methods on those interfaces are automatically included.
	Metrics interface {
		Retention
		Inventory
		Analytics
		GetBusinessMetrics(ctx context.Context, period, comparePeriod entity.TimeRange, granularity entity.MetricsGranularity) (*entity.BusinessMetrics, error)
		// GetDashboard returns the small, DB-trusted decision payload (headline + alerts +
		// action lists) without building the full BusinessMetrics god-object.
		GetDashboard(ctx context.Context, from, to time.Time, limit int) (*entity.Dashboard, error)
		// GetDashboardHeadline returns only the six headline decision figures for a window (no
		// action lists / alerts), using the same arithmetic as GetDashboard. Used to compute the
		// dashboard's period-over-period comparison cheaply.
		GetDashboardHeadline(ctx context.Context, from, to time.Time) (*entity.DashboardHeadline, error)
		// GetAlertThresholds / UpsertAlertThresholds read and write the operator-tunable
		// thresholds behind the dashboard alerts (alert_setting table).
		GetAlertThresholds(ctx context.Context) (entity.AlertThresholds, error)
		UpsertAlertThresholds(ctx context.Context, t entity.AlertThresholds) error
		// UpsertOpexLines writes OPEX line items (opex_line, NF-08), upserting on
		// (month, category, label). AmountBase is folded to base currency by the caller.
		UpsertOpexLines(ctx context.Context, rows []entity.OpexLineInsert) error
		// DeleteOpexLine removes one OPEX line by id.
		DeleteOpexLine(ctx context.Context, id int) error
		// ListOpexLines returns OPEX lines within the (inclusive) month bounds, optional category.
		ListOpexLines(ctx context.Context, f entity.OpexLineFilter) ([]entity.OpexLine, error)
		// UpsertOpexRecurring inserts (id==0) or updates a recurring OPEX template, returning its id.
		UpsertOpexRecurring(ctx context.Context, ins entity.OpexRecurringInsert, id int) (int, error)
		// ArchiveOpexRecurring stops a template from materialising further months.
		ArchiveOpexRecurring(ctx context.Context, id int) error
		// ListOpexRecurring returns recurring templates (active-only unless includeArchived).
		ListOpexRecurring(ctx context.Context, includeArchived bool) ([]entity.OpexRecurring, error)
		// MaterializeOpexRecurring books each active template into monthly opex_lines up to `upTo`,
		// folding each month at its own effective FX rate (loaded internally). Dedup is
		// (recurring_id, month); already-costed months are frozen, uncosted ones are recosted on a
		// later tick. Returns lines newly created (recosts excluded). Fails if FX history won't load.
		MaterializeOpexRecurring(ctx context.Context, upTo time.Time) (int, error)
		// UpsertEmployee inserts (id==0) or updates an employee-registry row, returning its id (gap-07
		// v2 A). The registry links salary OpexRecurring templates to a person via employee_id.
		UpsertEmployee(ctx context.Context, ins entity.EmployeeInsert, id int) (int, error)
		// ArchiveEmployee soft-archives an employee; linked recurring templates keep their employee_id.
		ArchiveEmployee(ctx context.Context, id int) error
		// ListEmployees returns registry rows (active-only unless includeArchived).
		ListEmployees(ctx context.Context, includeArchived bool) ([]entity.Employee, error)
		// ListVatRates / UpsertVatRates read and write the destination-country VAT rates
		// (vat_rate table) used to compute net-of-VAT revenue.
		ListVatRates(ctx context.Context) ([]entity.VatRate, error)
		UpsertVatRates(ctx context.Context, rates []entity.VatRate) error
		// GetEmailMetricsSummary aggregates email delivery counters for a date range and computes rates.
		GetEmailMetricsSummary(ctx context.Context, from, to time.Time) (*entity.EmailMetricsSummary, error)
		// GetPeriodOrderCount returns the number of placed orders (valid statuses) in [from, to).
		GetPeriodOrderCount(ctx context.Context, from, to time.Time) (int, error)
		// GetRevenueByCountry returns revenue breakdown by country with share % and AOV.
		GetRevenueByCountry(ctx context.Context, from, to time.Time) ([]entity.GeographyMetric, error)
		// GetCountryEconomics returns per-country profitability (margin, contribution, profit/order, LTV).
		GetCountryEconomics(ctx context.Context, from, to time.Time) ([]entity.CountryEconomicsRow, error)
		// GetCountryLogistics returns per-country fulfilment durations, on-time rate, shipping cost, returns.
		GetCountryLogistics(ctx context.Context, from, to time.Time) ([]entity.CountryLogisticsRow, error)
		// GetCountryDemand returns the DB side of per-country demand (orders, AOV, new/returning, top cats).
		GetCountryDemand(ctx context.Context, from, to time.Time) ([]entity.CountryDemandRow, error)
		// GetCustomerSegmentation returns AOV-based customer segmentation (high/medium/low tiers).
		GetCustomerSegmentation(ctx context.Context, from, to time.Time) ([]entity.CustomerSegmentRow, error)
		// GetOrderValueBands buckets net-revenue orders into fixed order-value bands (upsell view).
		GetOrderValueBands(ctx context.Context, from, to time.Time) ([]entity.OrderValueBandRow, error)
		// GetDeliveryMetrics reports fulfilment durations + on-time rate for orders placed in the period.
		GetDeliveryMetrics(ctx context.Context, from, to time.Time) (entity.DeliverySection, error)
		// GetRevenueForecast projects net revenue for the calendar month containing asOf (DB-only).
		GetRevenueForecast(ctx context.Context, asOf time.Time) (entity.RevenueForecast, error)
		// GetProfitability assembles the profitability tab (margin, CPO/CAC/LTV·CAC, opex roll-up).
		GetProfitability(ctx context.Context, period, comparePeriod entity.TimeRange) (entity.ProfitabilitySection, error)
		// GetRFMAnalysis returns RFM (Recency, Frequency, Monetary) customer segmentation.
		GetRFMAnalysis(ctx context.Context, from, to time.Time) ([]entity.RFMSegmentRow, error)
		// GetMarginByStyle rolls the per-SKU margin breakdown up to the style (tech card) via
		// product.primary_tech_card_id; products with no primary card fall into a "no style" row.
		GetMarginByStyle(ctx context.Context, from, to time.Time, limit int) ([]entity.MarginByStyleRow, error)
		// GetStyleMargin returns the lifetime sales margin for one style (all its colourway SKUs) as a
		// single MarginByStyleRow, or nil when the style has no sales. Sales anchor of GetStyleEconomics.
		GetStyleMargin(ctx context.Context, techCardID int) (*entity.MarginByStyleRow, error)
		// GetStyleSampleSummary returns a style's sample count and the warehouse-material cost they
		// consumed (informational, not folded into the sales net) — NF-09 style economics.
		GetStyleSampleSummary(ctx context.Context, techCardID int) (entity.StyleSampleSummary, error)
		// GetStyleMaterialsFromStock returns the net warehouse-material cost issued into a style's
		// production runs (base EUR) — the material actuals for the production summary (NF-09).
		GetStyleMaterialsFromStock(ctx context.Context, techCardID int) (entity.StyleMaterialsFromStock, error)
		// GetChannelRoasSettled attributes settled order revenue to marketing channels via the
		// bq_order_channel map (order.ga_client_id → last non-direct UTM), returning per-channel settled
		// revenue, order count and new-customer count over the period (task 20 step 2). Spend/ROAS/CAC
		// are layered on by the caller from channel_spend.
		GetChannelRoasSettled(ctx context.Context, from, to time.Time) ([]entity.ChannelSettledRow, error)
		// GetCogsStructure decomposes the cost of goods sold in the period into its components
		// (materials / cmt / … / unattributed) from each product's cost_breakdown snapshot.
		GetCogsStructure(ctx context.Context, from, to time.Time) ([]entity.CogsStructureRow, error)
		// GetInventoryValuation is the money view of the warehouse: cost frozen in stock, dead
		// stock (unsold in the window), and damage/loss write-offs in the period, valued at the
		// current plan cost_price with uncosted stock counted honestly.
		GetInventoryValuation(ctx context.Context, from, to time.Time, limit int) (*entity.InventoryValuation, error)
	}

	Support interface {
		GetSupportTicketsPaged(ctx context.Context, limit, offset int, orderFactor entity.OrderFactor, filters entity.SupportTicketFilters) ([]entity.SupportTicket, int, error)
		GetSupportTicketById(ctx context.Context, id int) (entity.SupportTicket, error)
		GetSupportTicketByCaseNumber(ctx context.Context, caseNumber string) (entity.SupportTicket, error)
		UpdateStatus(ctx context.Context, id int, status entity.SupportTicketStatus) error
		UpdatePriority(ctx context.Context, id int, priority entity.SupportTicketPriority) error
		UpdateCategory(ctx context.Context, id int, category string) error
		UpdateInternalNotes(ctx context.Context, id int, notes string) error
		SubmitTicket(ctx context.Context, ticket entity.SupportTicketInsert) (string, error)
	}

	Promo interface {
		AddPromo(ctx context.Context, promo *entity.PromoCodeInsert) error
		UpdatePromoCode(ctx context.Context, promo *entity.PromoCodeInsert) error
		ListPromos(ctx context.Context, limit, offset int, orderFactor entity.OrderFactor) ([]entity.PromoCode, error)
		DeletePromoCode(ctx context.Context, code string) error
		DisablePromoCode(ctx context.Context, code string) error
		DisableVoucher(ctx context.Context, promoID sql.NullInt32) error
	}

	Archive interface {
		AddArchive(ctx context.Context, archiveInsert *entity.ArchiveInsert) (int, error)
		UpdateArchive(ctx context.Context, id int, archiveInsert *entity.ArchiveInsert) error
		GetArchivesPaged(ctx context.Context, limit int, offset int, orderFactor entity.OrderFactor) ([]entity.ArchiveList, int, error)
		DeleteArchiveById(ctx context.Context, id int) error
		GetArchiveById(ctx context.Context, id int) (*entity.ArchiveFull, error)
		GetArchiveByCode(ctx context.Context, code string) (*entity.ArchiveFull, error)
		GetArchiveTranslations(ctx context.Context, id int) ([]entity.ArchiveTranslation, error)
	}

	// Models manages fit/fashion model profiles and their body measurements.
	Models interface {
		AddModel(ctx context.Context, m *entity.ModelInsert) (int, error)
		UpdateModel(ctx context.Context, id int, m *entity.ModelInsert) error
		DeleteModel(ctx context.Context, id int) error
		GetModelById(ctx context.Context, id int) (*entity.Model, error)
		ListModels(ctx context.Context, limit, offset int, orderFactor entity.OrderFactor, gender, nameSearch string) ([]entity.Model, int, error)
		GetModelMannequinPose(ctx context.Context, modelID int) (*entity.StoredModelMannequinPose, error)
		PutModelMannequinPose(ctx context.Context, modelID int, pose entity.ModelMannequinPoseV2, expected entity.ModelMannequinPoseRevisionGuard, updatedBy string) (*entity.StoredModelMannequinPose, error)
	}

	// Fittings manages garment try-on sessions with their sizes and media, plus the structured S26
	// change-request items (dedicated CRUD so their id is stable for carry-over).
	Fittings interface {
		AddFitting(ctx context.Context, f *entity.FittingInsert) (int, error)
		UpdateFitting(ctx context.Context, id int, f *entity.FittingInsert, expectedLockVersion int) error
		// UpdateFittingAndListOrphanedPatternURLs performs the same mutation and returns bucket-owned
		// pattern URLs that became globally unreferenced when the transaction committed.
		UpdateFittingAndListOrphanedPatternURLs(ctx context.Context, id int, f *entity.FittingInsert, expectedLockVersion int) ([]string, error)
		DeleteFitting(ctx context.Context, id int) error
		// DeleteFittingAndListOrphanedPatternURLs collects pattern URLs before the cascading delete and
		// returns only those no other card/fitting references after the transaction.
		DeleteFittingAndListOrphanedPatternURLs(ctx context.Context, id int) ([]string, error)
		GetFittingById(ctx context.Context, id int) (*entity.Fitting, error)
		ListFittings(ctx context.Context, limit, offset int, orderFactor entity.OrderFactor, productID, modelID, techCardID int) ([]entity.Fitting, int, error)
		// Structured change requests (S26): individually managed so carried_from_id / carry-over hold.
		AddFittingChangeRequest(ctx context.Context, cr *entity.FittingChangeRequest) (int, error)
		UpdateFittingChangeRequest(ctx context.Context, id int, cr *entity.FittingChangeRequest) error
		DeleteFittingChangeRequest(ctx context.Context, id int) error
		// ListOpenFittingChangeRequests is the carry-over view: a style's open remark tips from earlier
		// rounds (beforeRound > 0 scopes to rounds < beforeRound; 0 = all).
		ListOpenFittingChangeRequests(ctx context.Context, techCardID, beforeRound int) ([]entity.FittingChangeRequest, error)
	}

	// Tasks manages the internal team kanban (task manager): cards with content,
	// board/status/position placement, labels, media and comments.
	Tasks interface {
		SubmitTaskReview(context.Context, entity.TaskReview) (*entity.TaskReview, error)
		DecideTaskReview(context.Context, int, int, string, string, string) (int, error)
		ListTaskReviews(context.Context, int, int, int) ([]entity.TaskReview, error)

		AddTask(ctx context.Context, t *entity.Task) (int, error)
		GetTaskById(ctx context.Context, id int) (*entity.Task, error)
		// GetTaskIdByTicker: the task a ticker ("LEK-67") names, by the board's current key or a key it had
		// before a rename. sql.ErrNoRows when malformed or missing.
		GetTaskIdByTicker(ctx context.Context, ref string) (int, error)
		// UpdateTask: editor (the caller's username) authors the description version the write
		// records (0504).
		UpdateTask(ctx context.Context, id int, t *entity.TaskInsert, editor string) error
		// MoveTask: a zero board ref keeps the current board; entity.ErrTaskBoardNotFound when the ref
		// names no board.
		MoveTask(ctx context.Context, id int, board entity.TaskBoardRef, status entity.TaskStatus, position int, changedBy string) error
		DeleteTask(ctx context.Context, id int) error
		ListTasks(ctx context.Context, f entity.TaskListFilter) ([]entity.Task, int, error)
		GetTaskClosedByIds(ctx context.Context, ids []int) (map[int]entity.TaskClosed, error)
		GetTaskTimingByIds(ctx context.Context, ids []int) (map[int]entity.TaskTiming, error)
		ListTaskIdsToAutoArchive(ctx context.Context, closedBefore time.Time) ([]int, error)
		AddTaskComment(ctx context.Context, c *entity.TaskCommentInsert, author string) (int, error)
		ListTaskComments(ctx context.Context, taskID int) ([]entity.TaskComment, error)
		// ListTaskDescriptionVersions: newest first, full texts; a missing task has none (0504).
		ListTaskDescriptionVersions(ctx context.Context, taskID int) ([]entity.TaskDescriptionVersion, error)
		// GetTaskDescriptionVersion: sql.ErrNoRows (wrapped) when the version is missing or belongs
		// to another task.
		GetTaskDescriptionVersion(ctx context.Context, taskID, versionID int) (*entity.TaskDescriptionVersion, error)

		// --- @-упоминания (0505) ---

		// TaskDescription returns a task's description ("" for NULL); sql.ErrNoRows (wrapped) when missing.
		TaskDescription(ctx context.Context, taskID int) (string, error)
		// AddTaskMentions records mentions; a repeat of (comment, person) is skipped.
		AddTaskMentions(ctx context.Context, ms []entity.TaskMentionInsert) error
		// ListTaskMentions: the person's mentions newest first (limit 0 = 50, at most 200) and their unread count.
		ListTaskMentions(ctx context.Context, mentioned string, limit int) ([]entity.TaskMention, int, error)
		// ReadTaskMentions marks the person's mentions read (ids, or all) and returns the unread left.
		ReadTaskMentions(ctx context.Context, mentioned string, ids []int, all bool) (int, error)
		// ListTaskEvents: a task's change history newest first, comment lines left out (0513).
		ListTaskEvents(ctx context.Context, taskID int) ([]entity.TaskEvent, error)
		// ListTaskInbox: the person's inbox (event lines and mentions) newest first, and the unread count.
		ListTaskInbox(ctx context.Context, me string, limit int) ([]entity.TaskInboxItem, int, error)
		// ReadTaskInbox marks event lines / mentions read (or all) and returns the unread left.
		ReadTaskInbox(ctx context.Context, me string, eventIDs, mentionIDs []int, all bool) (int, error)
		// ReadTaskInboxForTask marks read everything in the person's inbox about one task.
		ReadTaskInboxForTask(ctx context.Context, me string, taskID int) (int, error)
		// ListTaskReminderPeople: live accounts with an open task due before until or an unread inbox line.
		ListTaskReminderPeople(ctx context.Context, until time.Time) ([]entity.TaskReminderPerson, error)
		// ListTasksDueBefore: the person's open tasks due before until, soonest first (at most 50).
		ListTasksDueBefore(ctx context.Context, username string, until time.Time) ([]entity.TaskDigestTask, error)
		// MarkTaskNoticeSent records a reminder letter; false when it was recorded already.
		MarkTaskNoticeSent(ctx context.Context, recipientID int, kind, key string) (bool, error)
		// UnmarkTaskNoticeSent forgets a notice whose letter could not be queued.
		UnmarkTaskNoticeSent(ctx context.Context, recipientID int, kind, key string) error
		ArchiveTask(ctx context.Context, id int) error
		UnarchiveTask(ctx context.Context, id int) error

		// --- Boards (0420): task_board rows; the six seeded ones keep the old enum as slug ---

		ListTaskBoards(ctx context.Context) ([]entity.TaskBoardEntry, error)
		// GetTaskBoardById: sql.ErrNoRows (wrapped) when missing.
		GetTaskBoardById(ctx context.Context, id int) (*entity.TaskBoardEntry, error)
		// AddTaskBoard appends a custom board; a taken name is a unique violation.
		AddTaskBoard(ctx context.Context, name, ticker, createdBy string) (int, error)
		// ReorderTaskBoards atomically assigns positions 0..n-1. ids must name every current board
		// exactly once or it returns entity.ErrTaskBoardSetMismatch without changing any position.
		ReorderTaskBoards(ctx context.Context, ids []int) ([]entity.TaskBoardEntry, error)
		// RenameTaskBoard: sql.ErrNoRows when missing; a taken name is a unique violation.
		RenameTaskBoard(ctx context.Context, id int, name string) error
		// SetTaskBoardTicker sets a board's (normalized) ticker: sql.ErrNoRows when missing; a ticker
		// taken by another board is a unique violation.
		SetTaskBoardTicker(ctx context.Context, id int, ticker string) error
		// DeleteTaskBoard moves the board's tasks (archived included) to moveToId, appended per
		// column, then deletes it. entity.ErrTaskBoardNotFound / ErrTaskBoardLast /
		// ErrTaskBoardNotEmpty / ErrTaskBoardMoveTarget.
		DeleteTaskBoard(ctx context.Context, id, moveToId int) error
		// HealTaskBoardIds realigns board_id with a seeded task.board slug a pre-0420 binary moved.
		HealTaskBoardIds(ctx context.Context) (int64, error)
		AddTaskChecklistItem(ctx context.Context, taskID int, content string) (int, error)
		SetTaskChecklistItemDone(ctx context.Context, id int, done bool) error
		DeleteTaskChecklistItem(ctx context.Context, id int) error

		// --- Сабтаски и связи задач (0338) ---

		// SetTaskParent делает задачу сабтаской другой; parentID 0 = снять родителя. sql.ErrNoRows,
		// если самой задачи нет; entity.ErrTaskParentCycle, если предлагаемый родитель — потомок этой
		// задачи или она сама. Несуществующий РОДИТЕЛЬ доезжает нарушением внешнего ключа, как и
		// восемь глубоких ссылок карточки.
		SetTaskParent(ctx context.Context, taskID, parentID int, actor string) error
		// SetTaskFolders replaces the library folders attached to a task (0503). sql.ErrNoRows when
		// the task does not exist; a missing folder arrives as a foreign-key violation.
		SetTaskFolders(ctx context.Context, taskID int, folderIDs []int) error
		// AddTaskLink связывает две задачи ИДЕМПОТЕНТНО (повтор — no-op, не 1062). kind приезжает уже
		// развёрнутым в сторону хранилища: BLOCKED_BY снимается перестановкой концов В DTO, потому
		// что перспектива — свойство контракта. relates нормализуется здесь (min,max — инвариант
		// CHECK'а). entity.ErrTaskReverseBlock на прямую обратную пару blocks.
		AddTaskLink(ctx context.Context, fromTaskID, toTaskID int, kind entity.TaskLinkKind, createdBy string) error
		// DeleteTaskLink снимает связь; снять несуществующую — no-op по тому же доводу, что у
		// DetachFileFromTask: кнопка описывает ЖЕЛАЕМОЕ состояние.
		DeleteTaskLink(ctx context.Context, fromTaskID, toTaskID int, kind entity.TaskLinkKind, actor string) error

		// --- Удаление реплики (0339) ---

		// GetTaskCommentById читает реплику ПЕРЕД проверкой права «только свою»: автор хранится, а не
		// приезжает в запросе. sql.ErrNoRows, если реплики нет.
		GetTaskCommentById(ctx context.Context, id int) (*entity.TaskComment, error)
		// DeleteTaskComment удаляет реплику. sql.ErrNoRows, если удалять было нечего, — НЕ молчаливая
		// идемпотентность: хендлеру нужен NotFound, иначе «удалено» про несуществующее оставляет
		// реплику на экране. Право проверяет ХЕНДЛЕР, стор не знает зовущего.
		DeleteTaskComment(ctx context.Context, id int) error
		// Task templates (0512): saved task trees, see internal/store/task/templates.go.
		TaskTemplateTree(ctx context.Context, rootID int) (*entity.TaskTemplateNode, error)
		SaveTaskTemplate(ctx context.Context, rootID int, name, savedBy string) (*entity.TaskTemplateSummary, bool, error)
		ListTaskTemplates(ctx context.Context) ([]entity.TaskTemplateSummary, error)
		DeleteTaskTemplate(ctx context.Context, id int) error
		CreateTaskFromTemplate(ctx context.Context, c entity.TaskTemplateCopy) ([]int, error)

		// --- Файл ↔ задача, со стороны ФАЙЛА (Ф4) ---
		//
		// Эти три живут здесь, а не в Files, по тому же правилу, по которому классифицированы их
		// RPC: связь task_file принадлежит ЗАДАЧЕ (каскадит от неё), и в ответе — заголовки,
		// статусы и исполнители задач. Files про задачи не знает и знать не должен.

		// ListTasksByFileId answers «где этот файл ещё используется» from the FILE's side: the rows
		// the file card draws. Returns the projection, not Task — see entity.LibraryFileTask for why.
		//
		// ПОД ПРЕДИКАТОМ ВИДИМОСТИ (Ф7): файл, невидимый зовущему, отдаёт ПУСТОЙ список — тот же
		// ответ, что и несуществующий. Заголовки задач рассказывают, чем занят закрывший файл
		// человек, поэтому «где он используется» закрыто вместе с самим файлом.
		ListTasksByFileId(ctx context.Context, fileID int) ([]entity.LibraryFileTask, error)
		// AttachFileToTask links one file to one task IDEMPOTENTLY (a repeat is a no-op, not a raw
		// 1062) and puts the row at the END of that task's attachment order. sql.ErrNoRows, если
		// файл невидим зовущему (предикат Ф7) или его нет — эти два случая неразличимы намеренно.
		//
		// НАЗВАННАЯ ГОНКА, ПРИНЯТАЯ ПЛАНОМ: форма задачи сохраняется полным набором file_ids через
		// UpdateTask, который набор ЗАМЕЩАЕТ. Привязка, сделанная с карточки файла, пока чужая форма
		// задачи открыта, будет снесена сохранением этой формы. Окно сужается тем, что форма
		// перечитывает file_ids при открытии; настоящая починка — вне волны. Остаток назван, чтобы
		// пропавшую привязку не искали как баг.
		AttachFileToTask(ctx context.Context, fileID, taskID int) error
		// DetachFileFromTask removes that link. Detaching what is not attached is a no-op for the
		// same reason attach is idempotent: обе кнопки описывают ЖЕЛАЕМОЕ состояние, и повтор не
		// имеет права стать ошибкой.
		DetachFileFromTask(ctx context.Context, fileID, taskID int) error
	}

	// Files is the files-library storage: metadata of private S3 objects and the
	// topic labels they carry. Topics are LABELS, not folders — a file carries
	// several at once and may carry none. The bytes themselves belong to
	// FileStore; nothing here touches the bucket.
	//
	// ПРЕДИКАТ ВИДИМОСТИ ДЕЙСТВУЕТ НА ВСЁ, ЧТО НИЖЕ, И СИГНАТУР НЕ МЕНЯЕТ. Смотрящий приезжает из
	// ctx (username из JWT), поэтому у методов нет и не будет параметра «кто спрашивает»: параметр
	// можно забыть передать, а контекст есть всегда. Файл уровня `people` ПРОПАДАЕТ у того, кому
	// нельзя, — из выдач, из счётчиков и из записи (sql.ErrNoRows, то есть NotFound, а не
	// PermissionDenied: «нет прав» подтвердило бы существование). Загрузивший, названные поимённо,
	// владельцы и супер видят всегда. Единственное исключение — GetFileByPublicLink, у которого
	// зовущего нет вовсе (см. его комментарий).
	Files interface {
		// AddFile inserts the metadata row and links topics in one transaction.
		// Names in newTopics are created on the fly; an existing name resolves to
		// the existing topic instead of failing.
		AddFile(ctx context.Context, f *entity.LibraryFileInsert, topicIDs []int, newTopics []string) (int, error)
		GetFileById(ctx context.Context, id int) (*entity.LibraryFile, error)
		// GetFileIdByObjectKey is the id of the row owning objectKey (sql.ErrNoRows when none),
		// not filtered by visibility: it keeps a direct upload's completion idempotent.
		GetFileIdByObjectKey(ctx context.Context, objectKey string) (int, error)
		ListFiles(ctx context.Context, f entity.LibraryFileListFilter) ([]entity.LibraryFile, int, error)
		// ListFilesByIds resolves an explicit set (a task's attachments), preserving
		// the order of the given ids.
		ListFilesByIds(ctx context.Context, ids []int) ([]entity.LibraryFile, error)
		// FindFilesBySha256 backs the duplicate hint on upload. A duplicate is
		// reported, never rejected.
		FindFilesBySha256(ctx context.Context, sha256 string) ([]entity.LibraryFile, error)
		// UpdateFile renames the file and REPLACES its topic set.
		UpdateFile(ctx context.Context, id int, fileName string, topicIDs []int, newTopics []string) error
		// DeleteFile refuses while any task holds the file (returning
		// entity.ErrLibraryFileInUse naming the holders) and otherwise returns the
		// S3 keys behind it for best-effort bucket cleanup by the caller.
		DeleteFile(ctx context.Context, id int) (objectKeys []string, err error)
		// ListTopics returns topics newest interaction first (last_used_at), plus the two rail badges:
		// files carrying no topic, and the total file count. includeArchived brings
		// the archived topics back — the topics SCREEN sets it, the canvas rail and
		// the pickers do not (an archive visible in the pickers is not an archive).
		ListTopics(ctx context.Context, includeArchived bool) (topics []entity.FileTopicWithCount, untopiced, total int, err error)
		CreateTopic(ctx context.Context, name, description string) (int, error)
		RenameTopic(ctx context.Context, id int, name, description string) error
		// DeleteTopic refuses while files still carry the topic — deleting it would
		// silently unlabel them into «Разобрать». Returns what went with the topic: how
		// many STYLES lost their link (0321, cascading key) and how many TASKS lost their
		// project (0322, SET NULL — the card survives, it is about work, not about the
		// shoot). A project with no files but with styles or cards attached deletes
		// normally. Оба числа точные (ни стиль, ни задача не файл библиотеки, предикат
		// видимости к ним не применяется) и возвращаются по тому же доводу, что три числа
		// понижения: молчаливая потеря обнаружилась бы через месяц.
		DeleteTopic(ctx context.Context, id int) (entity.FileTopicDeleteResult, error)
		// MergeTopics folds source into target and deletes source, returning how
		// many files gained the target topic. Style links AND task project links move
		// to the target too — both keys would otherwise let the source's DELETE drop
		// them without a single refusal. При слиянии ПРОЕКТОВ словарь ролей источника
		// доезжает в цель по ИМЕНАМ, и строки связи получают id одноимённой роли ЦЕЛИ
		// (0323): id роли источника в целевом проекте не значит ничего. The only way out of a duplicated label:
		// DeleteTopic refuses on a topic in use, and that is the one that needs merging.
		MergeTopics(ctx context.Context, sourceID, targetID int) (movedFiles int, err error)
		// AssignTopics ADDS topics to a set of files (never replaces their set) and
		// returns how many links were created. Names in newTopics are created on the
		// fly, exactly as on upload.
		AssignTopics(ctx context.Context, fileIDs, topicIDs []int, newTopics []string) (assigned int, err error)
		// SetFilePreview points the file at a new preview object and returns the key
		// it replaced, for best-effort bucket cleanup by the caller.
		SetFilePreview(ctx context.Context, id int, previewKey string) (previousKey string, err error)

		// --- Группировка: проект × роль (0320) ---
		//
		// Тема получает ТИП, а роль файла в проекте живёт на СТРОКЕ СВЯЗИ library_file_topic.
		// Не меткой на файле: плоский набор меток теряет пару, и «съёмка × референс» находил бы
		// снимок, который был референсом в лукбуке, — молча и правдоподобно. «Одна роль на файл
		// в проекте» при этом не правило, а форма: UNIQUE(file_id, topic_id) даёт одну строку на
		// пару, у строки одно поле роли.

		// UpdateTopicMeta REPLACES a topic's kind, dates and archive flag and returns WHAT THE
		// DEMOTION TOOK AWAY: visible link rows that lost their role (0320), styles that lost
		// their link to the project (0321), and kanban cards that lost it too (0322). Все три
		// нули во всех остальных случаях. Замена безопасна потому, что RPC новый: старого
		// клиента, который прислал бы пустой kind и молча понизил проект, у него нет.
		UpdateTopicMeta(ctx context.Context, m entity.FileTopicMetaUpdate) (entity.FileTopicMetaResult, error)
		// ListRoles returns the role vocabulary OF ONE PROJECT (projectTopicID > 0), each role
		// counted under the visibility predicate; 0 отдаёт все роли с их владельцами и служит
		// ИНДЕКСОМ ДЛЯ РАЗРЕШЕНИЯ (экран тем, старая ссылка `?frole=N`), а не словарём для
		// выбора. Пустые роли остаются в ответе (предикат в ON внешнего соединения) — «готовое:
		// пусто» и есть половина ценности разбивки.
		ListRoles(ctx context.Context, includeArchived bool, projectTopicID int) ([]entity.FileRoleWithCount, error)
		// UpsertRole creates (id = 0) or edits one role. ЕДИНСТВЕННАЯ точка создания роли —
		// именно это и означает «закрытый словарь» механически, а не по договорённости.
		// Совпадение имени НЕ схлопывается в существующую роль: 1062 (теперь по ПАРЕ «проект,
		// имя») доезжает до хендлера. Создание требует темы kind=project
		// (entity.ErrFileRoleNeedsProject), правка проект не двигает
		// (entity.ErrFileRoleProjectImmutable): роль не переезжает между проектами никогда.
		UpsertRole(ctx context.Context, r entity.FileRoleUpsert) (int, error)
		// MergeRoles folds source into target and deletes source, returning how many VISIBLE
		// link rows changed role. Проще слияния тем: роль — колонка, дедуплицировать нечего.
		// Только внутри ОДНОГО проекта (entity.ErrFileRoleProjectMismatch) — иначе строки связи
		// источника получили бы роль чужого проекта.
		MergeRoles(ctx context.Context, sourceID, targetID int) (movedLinks int, err error)
		// SetFileRoles puts a batch of files into ONE project in ONE role (roleID = 0 clears the
		// role, leaving the file in the project) and returns how many link rows changed. Строка
		// связи заводится, если файла в проекте ещё не было. Семантика пачки — как у
		// AssignTopics: один невидимый id отказывает всей пачке (sql.ErrNoRows). Роль вне
		// проекта отвергается (entity.ErrRoleNeedsProjectTopic), роль ЧУЖОГО проекта —
		// entity.ErrFileRoleForeignProject (первый слой инварианта; второй — составной внешний
		// ключ), заархивированная роль назначается отказом, а снимается свободно.
		SetFileRoles(ctx context.Context, fileIDs []int, projectTopicID, roleID int) (updated int, err error)

		// --- Проект ↔ стиль: «каким файлом сделана эта вещь» (0321) ---
		//
		// Обратная сторона Ф0: там «что лежит в этой съёмке», здесь «какие проекты касаются этой
		// вещи». Связь многие-ко-многим потому, что множественны ОБЕ стороны: съёмка покрывает
		// капсулу, а бекап CLO — одну вещь, которая при этом попадает и в съёмку, и в лукбук.

		// LinkTopicStyle attaches a style to a PROJECT topic. Идемпотентно: повтор — no-op, а не
		// отказ по уникальному ключу (кнопка живёт на двух экранах сразу). Тема не проект —
		// entity.ErrStyleNeedsProjectTopic (InvalidArgument), а не отказ внешнего ключа; темы или
		// стиля нет — sql.ErrNoRows. Заархивированный проект привязку ПРИНИМАЕТ: бекап кладут
		// после того, как отсняли.
		LinkTopicStyle(ctx context.Context, topicID, techCardID int) error
		// UnlinkTopicStyle detaches a style. Идемпотентно; тип темы не проверяется — уборка не
		// имеет права требовать сначала вернуть тип обратно.
		UnlinkTopicStyle(ctx context.Context, topicID, techCardID int) error
		// ListTopicStyles returns the styles a project is about. sql.ErrNoRows на несуществующей
		// теме. Поле PreviewURL оставляет ПУСТЫМ — его заполняет вызывающий из
		// TechCards().PreviewURLsByTechCardIds: правило выбора картинки живёт там, и вторая его
		// реализация здесь разошлась бы с первой молча.
		ListTopicStyles(ctx context.Context, topicID int) ([]entity.FileTopicStyleRef, error)
		// ListStyleProjects returns the projects a style is mentioned in — ГЛАВНЫЙ вопрос фазы,
		// который задаёт карточка вещи. Число файлов в каждом проекте считается ПОД ПРЕДИКАТОМ
		// ВИДИМОСТИ: иначе карточка вещи стала бы боковым каналом, через который видно, что в
		// проекте есть скрытые файлы. Несуществующий стиль отдаёт ПУСТОЙ список, а не отказ —
		// отличимый отказ был бы оракулом существования тех-карт для обладателя одного files:read.
		// Архивные проекты приезжают ПОМЕЧЕННЫМИ и в конце списка, а не прячутся: вопрос
		// исторический, и законченная съёмка — это и есть ответ.
		ListStyleProjects(ctx context.Context, techCardID int) ([]entity.StyleProjectLink, error)
		// SetFileOwners REPLACES the file's owner set (owners come in ones and twos
		// and the caller has just seen the whole current set). An empty set is legal
		// — a file with nobody keeping it is honest. adminIDs must be deduped by the
		// caller: a repeat reaches the unique key as a raw 1062. Returns
		// sql.ErrNoRows when the file is gone. WHO may call it is decided by the
		// handler, not here.
		SetFileOwners(ctx context.Context, fileID int, adminIDs []int, addedBy string) error

		// --- Обсуждение файла (Ф5) ---
		//
		// Лента ПЛОСКАЯ: ветки не заводятся ни здесь, ни в таблице. Право «править и удалять только
		// свою реплику» проверяет ХЕНДЛЕР (сравнением с username из JWT, супер — любую): стор не
		// знает, кто зовущий, и правило, размазанное по двум слоям, разошлось бы на первой правке.

		// ListComments returns the whole feed of one file, oldest first. Без пагинации намеренно:
		// обсуждение файла — это единицы реплик, и «показать ещё» здесь дороже, чем весь список.
		ListComments(ctx context.Context, fileID int) ([]entity.LibraryFileComment, error)
		// GetCommentById is what the «только свою реплику» rule reads before it lets an edit or a
		// delete through — the author is stored, not carried by the request. sql.ErrNoRows when the
		// remark is gone. Проверка «прочитал → сравнил → изменил» гоночная в теории; цена гонки
		// здесь — правка своей же реплики, которую в этот момент удалили, и ответ NotFound.
		GetCommentById(ctx context.Context, id int) (*entity.LibraryFileComment, error)
		// AddComment appends one remark and returns it AS STORED, so the feed draws what the server
		// actually wrote. author is the caller's JWT username; author_id стор выводит из неё сам
		// (одним оператором, как uploaded_by_id у файла) — две половины авторства не должны иметь
		// возможности разойтись.
		AddComment(ctx context.Context, fileID int, author, body string) (*entity.LibraryFileComment, error)
		// UpdateComment rewrites the body and STAMPS edited_at — метка «изменено» рисуется по нему,
		// потому что молча переписанная реплика это молча переписанный разговор.
		UpdateComment(ctx context.Context, id int, body string) (*entity.LibraryFileComment, error)
		DeleteComment(ctx context.Context, id int) error

		// --- Доступ: уровень, люди, публичная ссылка, журнал, витрина (Ф7) ---

		// GetFileAccess returns one file's access state (level, named people, the link row).
		// sql.ErrNoRows на невидимом файле — точка 12 предиката: сам блок доступа виден только тому,
		// кто видит файл, иначе код ответа подтверждает существование ограниченного файла.
		GetFileAccess(ctx context.Context, fileID int) (*entity.LibraryFileAccess, error)
		// SetFileAccess applies level AND people ATOMICALLY (SERIALIZABLE) and writes the journal
		// line for what changed. Атомарность здесь не про производительность: два вызова оставили бы
		// наблюдаемое окно, в котором файл уже ограничен, а список ещё пуст. WHO may call it —
		// загрузивший | владелец | супер — решает хендлер, не стор: иначе любой files:write открывал
		// бы чужой файл в интернет.
		SetFileAccess(ctx context.Context, fileID int, u entity.LibraryFileAccessUpdate) (*entity.LibraryFileAccess, error)
		// RotateFileLink bumps the epoch: every link issued so far dies INSTANTLY. Это и есть
		// «отозвать» — отзыва без пересоздания в этой механике не существует, потому что stateless
		// HMAC нечем найти, его можно только пережить поколением.
		RotateFileLink(ctx context.Context, fileID int, actor string) (*entity.LibraryFilePublicAccess, error)
		// ListFileAccessEvents returns the journal of one file, NEWEST FIRST and capped by limit:
		// журнал читают, чтобы ответить «кто это открыл», а ответ почти всегда в последней строке.
		ListFileAccessEvents(ctx context.Context, fileID int, limit int) ([]entity.LibraryFileAccessEvent, error)
		// ListSharedFiles is the витрина: everything that is `people` or `link` right now, under the
		// same visibility predicate as every other listing (супер видит всё). «Кто открыл» приезжает
		// из журнала ОДНИМ группированным запросом на страницу — это ровно то место, где N+1
		// заводится незаметно.
		ListSharedFiles(ctx context.Context, f entity.SharedLibraryFileFilter) ([]entity.SharedLibraryFile, int, error)
		// GetFileByPublicLink is the narrow read behind GET|HEAD /api/f/{token}.
		//
		// ЕДИНСТВЕННОЕ ЧТЕНИЕ БИБЛИОТЕКИ, КОТОРОЕ НЕ ИДЁТ ЧЕРЕЗ ПРЕДИКАТ ВИДИМОСТИ, и это не
		// исключение из правила, а его отсутствие: у публичного маршрута нет зовущего, чью
		// видимость можно было бы вычислить. Вместо предиката тут ТРИ проверки, и все на данных, а
		// не на JWT: access_level = 'link' на самой строке файла, совпадение epoch и живость срока.
		// Отсюда и узость типа — см. entity.LibraryFileLinkTarget.
		GetFileByPublicLink(ctx context.Context, fileID int) (*entity.LibraryFileLinkTarget, error)
		// RecordPublicAccess folds a DEBOUNCED batch of public-route hits into the rows (счётчик и
		// время последнего обращения). Пачкой, а не по одному попаданию, по образцу
		// RecordRunPackAccess: маршрут публичный, и запись в базу на каждый заход — это способ
		// уронить базу чужими руками. Статистика best-effort: потерянная пачка отвечает на вопрос
		// «пользуются ли ссылкой» чуть хуже и не значит больше ничего.
		RecordPublicAccess(ctx context.Context, counts map[int]int64, last map[int]time.Time) error

		// --- Markdown-заметки (Ф8) ---
		//
		// Заметка — обычный файл (content_type text/markdown), поэтому темы, владельцы, доступ,
		// обсуждение и задачи достаются ей даром, теми же методами выше. Своего здесь только текст,
		// и он ЛЕЖИТ В БАКЕТЕ: стор в бакет не ходит (см. шапку интерфейса), поэтому байты приносит
		// и уносит вызывающий, а стор двигает строку.

		// CreateNote inserts the note's row with its topics — та же транзакция и та же грамматика
		// тем, что у AddFile, плюс три колонки заметки (0318). Имя с `.md` и потолок текста —
		// забота хендлера: это правила ввода, а не свойства хранения.
		CreateNote(ctx context.Context, n *entity.LibraryNoteInsert, topicIDs []int, newTopics []string) (int, error)
		// GetNote returns the note's ROW under the visibility predicate (точка 9) — без текста.
		// Содержимое вызывающий читает по ObjectKey через FileStore.GetLibraryObject; разрез идёт
		// по слою, а не по удобству. sql.ErrNoRows, когда файла нет ИЛИ он невидим — эти два случая
		// снаружи неразличимы намеренно.
		GetNote(ctx context.Context, fileID int) (*entity.LibraryNote, error)
		// SaveNoteContent is the compare-and-set write: перечитывает строку в SERIALIZABLE-транзакции
		// и пишет, только если base_sha256 совпал ИЛИ вызывающий явно попросил force. Несовпадение —
		// это ДАННЫЕ ответа (Conflict + текущая версия), а не ошибка: клиент строит по ним баннер и
		// три исхода без второго запроса. Молчаливая перезапись невозможна по построению.
		//
		// Новый объект вызывающий заливает ДО вызова, старый удаляет ПОСЛЕ успешного возврата
		// (PreviousObjectKey) — порядок «строка раньше байтов» тот же, что в DeleteFile: упавшая
		// заливка не трогает строку вообще, а осиротевший объект стоит дешевле потерянного текста.
		SaveNoteContent(ctx context.Context, in entity.LibraryNoteSave) (*entity.LibraryNoteSaveResult, error)
		// ListNoteContentSaves returns who saved a note's text and when (0509), newest first; a zero
		// since lists all, otherwise saved_at > since; capped at 200. No visibility check here — the
		// caller reads the note row (GetNote) first.
		ListNoteContentSaves(ctx context.Context, fileID int, since time.Time) ([]entity.NoteContentSave, error)
		// SaveFileContent is the same compare-and-set write for a file that is not a note (a sheet
		// edited inside a task): no excerpt, and the preview is cleared because it would show the old
		// bytes. The caller uploads first and removes PreviousObjectKey and PreviousPreviewKey after a
		// successful return. A conflict is data; sql.ErrNoRows when the file is gone or invisible.
		SaveFileContent(ctx context.Context, in entity.LibraryFileContentSave) (*entity.LibraryFileContentSaveResult, error)
	}

	// Fulfillment is the orders-fulfillment board's storage: the board-owned
	// annotation (assignee/notes/checklist) overlaid on orders. Order STATUS
	// transitions (ship/deliver) are NOT here — they go through Order so the board
	// never duplicates order status.
	Fulfillment interface {
		// GetFulfillmentBoard returns the three columns (to_fulfill/shipped/
		// delivered) as a projection of orders, with each card's annotation
		// summary. deliveredLimit caps the (historical) delivered column.
		GetFulfillmentBoard(ctx context.Context, deliveredLimit int) (*entity.FulfillmentBoard, error)
		// GetOrderFulfillment returns an order's annotation (assignee/notes/
		// checklist), or (nil, nil) when the order has none yet.
		GetOrderFulfillment(ctx context.Context, orderUUID string) (*entity.OrderFulfillment, error)
		SetFulfillmentAssignee(ctx context.Context, orderUUID, assignee, createdBy string) error
		SetFulfillmentNotes(ctx context.Context, orderUUID, notes, createdBy string) error
		AddFulfillmentChecklistItem(ctx context.Context, orderUUID, content, createdBy string) (int, error)
		SetFulfillmentChecklistItemDone(ctx context.Context, id int, done bool) error
		DeleteFulfillmentChecklistItem(ctx context.Context, id int) error
	}

	// TechCards manages garment tech packs (техкарта): the header, size range,
	// linked products, sketch media, callouts and revision log.
	TechCards interface {
		AddTechCard(ctx context.Context, tc *entity.TechCardInsert) (int, error)
		// AddTechCardWithOpts is AddTechCard with CreateTechCard's replay key and guided flag (0407).
		// created=false is a replay: the id of the card the key already made, no insert — the caller
		// must skip its post-create work.
		AddTechCardWithOpts(ctx context.Context, tc *entity.TechCardInsert, opts entity.TechCardCreateOpts) (id int, created bool, err error)
		// TechCardIdByCreateRequestId returns the card made under a create replay key, or sql.ErrNoRows.
		TechCardIdByCreateRequestId(ctx context.Context, requestId string) (int, error)
		// CloneTechCardForSeason inserts the converted card and its non-TechCardInsert carry-over
		// (size chart, grade rule and assembly) in one transaction, under a source-version guard.
		CloneTechCardForSeason(ctx context.Context, sourceID, expectedSourceVersion int, tc *entity.TechCardInsert) (int, error)
		UpdateTechCard(ctx context.Context, id int, tc *entity.TechCardInsert, expectedLockVersion int) error
		// UpdateTechCardAndListOrphanedPatternURLs performs the same mutation and returns bucket-owned
		// pattern URLs that became globally unreferenced when the transaction committed.
		UpdateTechCardAndListOrphanedPatternURLs(ctx context.Context, id int, tc *entity.TechCardInsert, expectedLockVersion int) ([]string, error)
		// UpdateColorwayRecipe replaces a colourway's material recipe (usages), optimistically locked
		// on the shared tech_card.lock_version; returns the bumped version (S2/S3 recipe write-path).
		UpdateColorwayRecipe(ctx context.Context, colorwayID, expectedVersion int, usages []entity.TechCardColorwayUsage) (int, error)
		// ApplyColorwayPaletteToSlots colours the named BOM-line slots of a colourway from its saved
		// palette (T45, the explicit «apply to slots» door): garment-level usages of each slot take the
		// colour, a slot without one gets a colour-only row; nothing else of the recipe moves. Locked
		// on the shared tech_card.lock_version like UpdateColorwayRecipe.
		ApplyColorwayPaletteToSlots(ctx context.Context, colorwayID, expectedVersion int, assignments []entity.ColorwayPaletteSlotAssignment) (entity.ColorwayPaletteApplyResult, error)
		// GetColorwayRecipe returns a colourway's material recipe (usages), the read side of
		// UpdateColorwayRecipe (H1 fix: the write-path was restored — WS3/S2-S3 — without a matching
		// read, leaving a full-replace write unsafe to edit partially). Empty, not an error, for a
		// colourway with no recipe yet.
		GetColorwayRecipe(ctx context.Context, colorwayID int) ([]entity.TechCardColorwayUsage, error)
		// SuggestStyleNumber proposes the next free style number for a season (Q1): {SEASON}{YY}-{SEQ}.
		SuggestStyleNumber(ctx context.Context, seasonCode string, seasonYear int) (string, error)
		// Role assignments (Q5): responsible admin accounts on a card, multi per role.
		AssignTechCardRole(ctx context.Context, a entity.TechCardRoleAssignment) (entity.TechCardRoleAssignment, error)
		RemoveTechCardRoleAssignment(ctx context.Context, id int) error
		// ExitTechCardGuide clears TechCard.Guided (0407). Idempotent; sql.ErrNoRows only when the card
		// does not exist. Does not bump lock_version.
		ExitTechCardGuide(ctx context.Context, id int) error
		ListTechCardRoleAssignments(ctx context.Context, techCardID int) ([]entity.TechCardRoleAssignment, error)
		// ListStyleAssembly returns a garment style's assembly bill: the auxiliary components (labels/
		// tags) that physically go on/into it, resolved for display (WS7, §2.8).
		ListStyleAssembly(ctx context.Context, styleID int) ([]entity.StyleAssembly, error)
		// UpsertStyleAssembly full-replaces a garment style's assembly bill (empty list clears it);
		// components must be auxiliary cards. Field-tagged errors on a bad payload (WS7, §2.8).
		UpsertStyleAssembly(ctx context.Context, styleID int, items []entity.StyleAssemblyInsert, username string) error
		// GetTechCardNames returns id → name for the given tech cards (cheap header-only lookup used by
		// the packing spec to label garment styles without an N+1 GetTechCardById).
		GetTechCardNames(ctx context.Context, ids []int) (map[int]string, error)
		// ListAssemblyExampleCards reads up to limit OTHER sellable cards (≠ excludeID) with ≥ 4 join
		// operations, same category as excludeID's first, then the most recently updated, with their
		// joins and inputs in order — the house style of SuggestAssemblySkeleton (read-only).
		ListAssemblyExampleCards(ctx context.Context, excludeID, limit int) ([]entity.AssemblyExampleCard, error)
		// GetPatternViewerManifest is the narrow read behind the public pattern viewer
		// (GET /api/pv/{token}): style header, named size range, all pattern sheet rows and
		// the roll-goods BOM lines. Deliberately NOT GetTechCardById — that read carries the
		// whole card including costing, and this one feeds an unauthenticated endpoint.
		// sql.ErrNoRows when the card is absent.
		GetPatternViewerManifest(ctx context.Context, techCardID int) (*entity.PatternViewerCard, error)
		DeleteTechCard(ctx context.Context, id int) error
		// DeleteTechCardAndListOrphanedPatternURLs collects pattern URLs before the cascading delete and
		// returns only those no other card/fitting references after the transaction.
		DeleteTechCardAndListOrphanedPatternURLs(ctx context.Context, id int) ([]string, error)
		GetTechCardById(ctx context.Context, id int) (*entity.TechCard, error)
		// PackagingPickTargets says which of these ids a packaging item of this card may name: materials
		// of class packaging, auxiliary cards, the card's colourways. The save refuses the others; the
		// snapshot restore drops them first.
		PackagingPickTargets(ctx context.Context, cardID int, materialIDs, auxIDs []int) (entity.PackagingPickTargets, error)
		GetTechCardByIdConsistent(ctx context.Context, id int) (*entity.TechCard, error)
		// ExistingLibraryFileIds says which ids are still library files, with no viewer. It answers a
		// server-built write (the snapshot restore), not a person looking at the library.
		ExistingLibraryFileIds(ctx context.Context, ids []int) (map[int]bool, error)
		// GetTechCardSnapshot loads one tech_card_snapshot row OF THIS CARD; a missing id or one owned by
		// another card is sql.ErrNoRows.
		GetTechCardSnapshot(ctx context.Context, techCardID int, snapshotID int64) (*entity.TechCardSnapshot, error)
		// ListTechCardSnapshots returns lightweight history rows newest-first. beforeSnapshotID is an
		// exclusive keyset cursor; the body JSON is deliberately not loaded.
		ListTechCardSnapshots(ctx context.Context, techCardID int, beforeSnapshotID int64, limit int) ([]entity.TechCardSnapshot, error)
		// DeleteTechCardPatternRevisionAndListOrphanedPatternURLs removes one retained pattern
		// revision under the card's optimistic lock and returns its object URL only when no live row,
		// history row, card snapshot or release snapshot references that object after commit.
		DeleteTechCardPatternRevisionAndListOrphanedPatternURLs(ctx context.Context, techCardID int, historyID int64, expectedLockVersion int, actor string) ([]string, error)
		GetTechCardLockVersion(ctx context.Context, id int) (int, error)
		ListTechCards(ctx context.Context, limit, offset int, orderFactor entity.OrderFactor, filter entity.TechCardListFilter) ([]entity.TechCard, int, error)
		// GetStylePipeline returns the development board: one column per lifecycle stage with its count
		// and up to cardsPerStage light preview cards (gap-01).
		GetStylePipeline(ctx context.Context, cardsPerStage int) ([]entity.StylePipelineColumn, error)
		// PreviewURLsByTechCardIds resolves the SAME list thumbnail ListTechCards puts on a card, for
		// an explicit set of styles, in one batched query. Exists so the files library's «стили
		// проекта» list (0321) can print pictures WITHOUT a second implementation of the picking rule
		// (стадия × категория медиа × вид) — two of them would diverge silently and show a different
		// picture for the same garment in two places. A style with no media is simply absent from the
		// map.
		PreviewURLsByTechCardIds(ctx context.Context, ids []int) (map[int]string, error)
		// GetTechCardReadiness returns the raw counts a style's advance/release checklist is scored
		// against, in one round trip. sql.ErrNoRows when the card is absent.
		GetTechCardReadiness(ctx context.Context, techCardID int) (entity.TechCardReadinessFacts, error)
		// GetTechCardReadinessSnapshot returns the facts and enriched card from one read snapshot so
		// callers can compare signed section digests with the exact content those facts describe.
		GetTechCardReadinessSnapshot(ctx context.Context, techCardID int) (entity.TechCardReadinessFacts, *entity.TechCard, error)
		// GetStyleSizeChart returns a style's full size chart + the shared tech_card.lock_version (R5).
		// sql.ErrNoRows when the style is absent.
		GetStyleSizeChart(ctx context.Context, styleID int) (entity.StyleSizeChart, error)
		// UpdateStyleSizeChart replaces a style's ENTIRE size chart in one versioned request (R5,
		// full-replace) under the shared optimistic lock; entity.ErrTechCardConflict on a stale version.
		// gradeBaseSizeID + gradeSteps are the authoring grade rule behind the expanded cells and are
		// replaced in the same transaction (0 / empty clears the rule). picture nil keeps the stored
		// size chart picture; an empty-source picture removes it; any other replaces it with its lines.
		UpdateStyleSizeChart(ctx context.Context, styleID, expectedLockVersion int, cells []entity.StyleSizeChartCell, gradeBaseSizeID int, gradeSteps []entity.StyleSizeChartGradeStep, points []entity.StyleSizeChartPoint, pointsSet bool, shrinkage *decimal.Decimal, picture *entity.StyleSizeChartPicture) (entity.StyleSizeChart, error)
		// GetCostingFxRatesToBase returns the effective manual FX rate per currency (UPPERCASE
		// ISO → base-currency units per 1 unit), used to fold multi-currency costing into base.
		GetCostingFxRatesToBase(ctx context.Context) (map[string]decimal.Decimal, error)
		// ListCostingFxRates returns every stored rate (all effective dates) for admin display.
		ListCostingFxRates(ctx context.Context) ([]entity.CostingFxRate, error)
		// UpsertCostingFxRates inserts/updates rates by (currency, valid_from). Empty is a no-op.
		UpsertCostingFxRates(ctx context.Context, rates []entity.CostingFxRate) error
		// Material catalog (task 10): shared nomenclature a BOM line can optionally link to,
		// with an append-only price history.
		CreateMaterial(ctx context.Context, m *entity.MaterialInsert) (int, error)
		UpdateMaterial(ctx context.Context, id int, m *entity.MaterialInsert, expectedLockVersion int) error
		ArchiveMaterial(ctx context.Context, id int, archived bool) error
		GetMaterial(ctx context.Context, id int) (*entity.MaterialWithPrice, error)
		ListMaterials(ctx context.Context, section string, includeArchived bool) ([]entity.MaterialWithPrice, error)
		AddMaterialPrice(ctx context.Context, p entity.MaterialPrice) error
		ListMaterialPrices(ctx context.Context, materialID int) ([]entity.MaterialPrice, error)
		// SetMaterialSourceIfEmpty records one-hop conversion lineage without overwriting an existing source.
		SetMaterialSourceIfEmpty(ctx context.Context, materialID, sourceMaterialID int) error
		// SetFabricShrinkagePct stores the measured percent for fabric and always bumps material.lock_version.
		SetFabricShrinkagePct(ctx context.Context, materialID int, pct decimal.Decimal) error
		// Colour variants of an AUXILIARY card's warehouse output (0252): one stock bucket per
		// colour, extending the single tech_card.output_material_id of 0111. ZERO variants is legacy
		// single-output mode and behaves exactly as before; the first variant switches the card over.
		//
		// ListOutputVariants resolves colour name, material name/unit and on-hand for display.
		// UpsertOutputVariant writes ONE row (ins.Id 0 creates; ins.MaterialId 0 on create
		// auto-creates the bucket) and returns its id; it refuses a sellable card
		// (ErrTechCardNotAuxiliary), a released card (ErrTechCardReleased), a duplicate colour
		// (*entity.ValidationError), a bucket another variant already owns
		// (ErrOutputVariantMaterialClaimed) and a unit that disagrees with the card's other colours
		// (ErrOutputVariantUnitMismatch). DeleteOutputVariant hard-deletes the row (the bucket itself
		// survives) — ErrOutputVariantNotFound when it is already gone.
		//
		// ListOutputVariantsByCardIds is the batched read behind the packing spec's colour resolution:
		// card id → its colours, in ONE round trip. RETIRED colours are included deliberately — "your
		// colour exists but is switched off" is the one answer that must never be auto-substituted — as
		// is each bucket's material.archived. Cards with no colours at all are absent from the map
		// (legacy single-output mode).
		ListOutputVariants(ctx context.Context, techCardID int) ([]entity.TechCardOutputVariant, error)
		ListOutputVariantsByCardIds(ctx context.Context, techCardIDs []int) (map[int][]entity.TechCardOutputVariant, error)
		UpsertOutputVariant(ctx context.Context, techCardID int, ins entity.TechCardOutputVariantInsert, username string) (int, error)
		DeleteOutputVariant(ctx context.Context, id int) error
		// Saved раскладки (markers, 0257). SaveMarker upserts by id (0 creates; last-write-wins, no
		// lock_version bump — see the store), refusing an incomplete layout (ErrMarkerIncomplete), a
		// released card, a size outside the card's range or an unknown bom_line_key. GetMarker is
		// the only read carrying the layout blob; summaries ride GetTechCardById.
		//
		// ЧЕРНОВИК (is_draft, 0299) is the one way past ErrMarkerIncomplete: ins.IsDraft is the
		// caller's CONSENT to store a layout the движок could not finish (placed < total), and the
		// column is derived from the counts rather than copied from that flag — so the flag cannot
		// mark a complete раскладка as a draft, and a re-run that finally laid everything clears it in
		// the same write. placed > total stays refused always. A downgrade of a stored раскладка to a
		// draft is refused while it is the НОРМА, while a секция настила stands on it, or while a
		// recipe row stamps it as the source of its norm — all three already turn its length into
		// money. Only PlacedCount is server-verified (dto counts the blob's placements); TotalCount
		// remains a client claim, so «not a draft» is not proof of completeness.
		//
		// A draft names no consumption on the wire, cannot be designated a norm, cannot be a recipe's
		// norm_marker_id stamp and cannot be a lay section's раскладка.
		//
		// ins.ProductionRunId decides OWNERSHIP (run_id, 0282) and is written on CREATE ONLY: a save
		// that would move an existing раскладка between the card and a прогон is refused as a field
		// violation, because ownership is what decides whether the row dies with a run and whether a
		// секция настила may stand on it. Whoever needs the other kind copies the geometry (Р2).
		// GetTechCardById's markers, the card list's marker badge and the Ф1.8 direction report all
		// count КАРТОЧНЫЕ раскладки only; a run's are read through ListRunMarkers below.
		SaveMarker(ctx context.Context, techCardID, id int, ins entity.TechCardMarkerInsert, username string) (int, error)
		GetMarker(ctx context.Context, id int) (*entity.TechCardMarker, error)
		// ListRunMarkers returns the РАСКРОЙНЫЕ раскладки of ONE production run (tech_card_marker.run_id,
		// 0282) WITHOUT their layout blobs — the set the lay editor picks a section's marker from, and the
		// only read that returns them at all (a run's markers are hidden from the card's list). The
		// geometry of the markers a lay actually names is fetched through GetMarker and memoised per
		// marker_id by the caller.
		ListRunMarkers(ctx context.Context, runID int) ([]entity.TechCardMarkerSummary, error)
		// DeleteMarker removes a раскладка. Refuses on a released card, and — since Ф4 — on a
		// раскладка a секция настила stands on (ErrMarkerUsedByLay, wrapped with the настилы BY NAME).
		// That guard is the application's RESTRICT: fk_prlays_marker is CASCADE and must be, or
		// deleting a run would depend on InnoDB's cascade order.
		DeleteMarker(ctx context.Context, id int) error
		// SetMarkerNorm designates one раскладка as the НОРМИРОВОЧНАЯ one for its cloth (Ф3.4), or
		// clears it, and returns the id of the previous norm of the SAME cloth (0 = there was none).
		// The ONLY writer of is_norm: SaveMarker does not list the column, so re-saving geometry can
		// neither seize a norm nor lose one. Exclusivity within (card, BOM line) is held by this
		// transaction rather than by a UNIQUE index — see the store for the ERROR 1761 that rules the
		// index out — which is why every reader owes a deterministic tiebreak (entity.SelectNorm).
		// Refuses a раскройная раскладка (run_id) and a ЧЕРНОВИК (is_draft, 0299) in BOTH directions,
		// clearing included: reporting «эта раскладка больше не норма» would imply it could have been
		// one, which is the misunderstanding both invariants exist to prevent.
		SetMarkerNorm(ctx context.Context, id int, isNorm bool, username string) (int, error)
		// ListFabricDirectionGaps reads the кампания Д1 worklist (Ф1.8): cards whose roll-goods BOM
		// lines still carry no направление ткани, with the counts an owner triages by. techCardID
		// 0 = all cards. Every such card comes back — deciding which belong on a worklist is
		// entity.BuildFabricDirectionGapReport's job, not the store's.
		ListFabricDirectionGaps(ctx context.Context, techCardID int) ([]entity.FabricDirectionGapCard, error)
		// RepriceTechCardBom pulls the current catalog price into every catalog-linked BOM line of a
		// DRAFT card, stamping price_source='catalog' (production-costing Phase 3). Returns the
		// visited lines + the count of unlinked lines it could not touch.
		RepriceTechCardBom(ctx context.Context, tcID int, baseCurrency string) ([]entity.RepricedBomLine, int, error)
		// ListCostingMigrationExceptions reads the Phase 2 scalar→BOM migration exception report;
		// techCardID 0 = all cards.
		ListCostingMigrationExceptions(ctx context.Context, techCardID int) ([]entity.CostingMigrationException, error)
		// GetTechCardPatternSizeIndex returns a card's stored DXF size-token index, keyed by fabric
		// scope_key (Ф6.3, 0280). A missing key means «nobody has run the audit for that scope», which
		// the readiness gate must render as NO VERDICT — never as «that scope has no sizes».
		GetTechCardPatternSizeIndex(ctx context.Context, techCardID int) (map[string]entity.PatternSizeIndexRow, error)
		// PutTechCardPatternSizeIndex stores one scope's parsed size tokens. The sheet-set fingerprint
		// is computed BY THE STORE out of its own tech_card_size_pattern rows, and a client sheet list
		// that disagrees with the scope's membership is refused — that is the whole safety property of
		// the table, so it may not move to the caller.
		PutTechCardPatternSizeIndex(ctx context.Context, in entity.PatternSizeIndexWrite) (entity.PatternSizeIndexResult, error)
		// GetTechCardPieceAreas returns a card's measured cut-piece areas (Ф0, 0297), grouped by
		// fabric scope, with staleness already resolved against today's sheets. A missing scope means
		// «nobody has measured that fabric» — a different sentence, and a different next action, from
		// «that fabric needs no cloth».
		GetTechCardPieceAreas(ctx context.Context, techCardID int) (map[string]entity.PieceAreaScope, error)
		// SaveTechCardPieceAreas replaces ONE fabric scope's measured areas. Like the size index
		// above, the sheet-set fingerprint is computed BY THE STORE from its own rows and a client
		// sheet list that disagrees with the scope's membership is refused: areas measured over a
		// different set of files would answer for files nobody read, and an understated area
		// understates the norm, which is discovered in the warehouse rather than on screen.
		SaveTechCardPieceAreas(ctx context.Context, in entity.PieceAreaWrite) (entity.PieceAreaResult, error)
		// PutTechCardPatternSemanticSidecar is the post-save, row-locked CAS for canonical browser
		// semantics. Get returns sql.ErrNoRows when the current pattern has no attachment and refuses
		// stored digest/revision drift as corruption.
		PutTechCardPatternSemanticSidecar(ctx context.Context, in entity.PatternSemanticSidecarWrite) (entity.PatternSemanticSidecar, error)
		GetTechCardPatternSemanticSidecar(ctx context.Context, techCardID int, patternLineKey string) (entity.PatternSemanticSidecar, error)
		// GetTechCardSavedAssemblySnapshot exact-matches all eight saved-row fields in one REPEATABLE
		// READ transaction. The default reads selected topology and its sidecar. Complete-source V1
		// reads the live saved source rows and ordered Assembly inputs without physical admission.
		GetTechCardSavedAssemblySnapshot(ctx context.Context, in entity.SavedAssemblySnapshotRequest) (entity.SavedAssemblySnapshot, error)
		// GetTechCardSeams returns a card's seam decisions (tech_card_seam) with staleness resolved
		// against today's sheets + block links of each seam's pieces' fabric scopes.
		GetTechCardSeams(ctx context.Context, techCardID int) ([]entity.TechCardSeam, error)
		// UpsertTechCardSeams inserts or replaces seams by seam_key (rows not named are untouched),
		// stamps the server-side source fingerprint, and returns the card's full list. Locks the card
		// row FOR UPDATE first, refuses a released card, never bumps lock_version. `in` must already
		// have passed entity.ValidateTechCardSeamsWrite; the store adds the piece-membership check.
		UpsertTechCardSeams(ctx context.Context, in entity.TechCardSeamsWrite) ([]entity.TechCardSeam, int, error)
		// DeleteTechCardSeams removes seams by seam_key (unknown keys are not an error) and returns the
		// card's full list plus how many rows went. Same lock and released-card refusal as the upsert.
		DeleteTechCardSeams(ctx context.Context, techCardID int, seamKeys []string) ([]entity.TechCardSeam, int, error)
		// ChangeTechCardSeams applies one seam gesture — upsert, link, detach, delete — in ONE
		// transaction under the card's lock_version: expected_lock_version required and equal
		// (entity.ErrTechCardLockVersionMoved otherwise, nothing written), one bump when anything
		// changed, the response read in the same transaction.
		ChangeTechCardSeams(ctx context.Context, in entity.TechCardSeamsChange) (entity.TechCardSeamsChangeResult, error)
		// CLOTH FORM (0497). GetTechCardClothForm returns the best stored shape of a card × size ×
		// fit model slot — fresh (computed on today's inputs and this build), else the newest stale
		// one with today's structure, else none — and today's input as a state id (compare only).
		GetTechCardClothForm(ctx context.Context, in entity.ClothFormRead) (entity.ClothFormResult, error)
		// GetTechCardWithClothFormInput is GetTechCardByIdConsistent plus the save token of one slot
		// and its fit model's measurements and pose hash, all read in the same snapshot as the card
		// the client computes the shape on.
		GetTechCardWithClothFormInput(ctx context.Context, id int, slot entity.ClothFormSlot) (*entity.TechCard, entity.ClothFormCardInput, error)
		// SaveTechCardClothForm stores a shape under the input its token names; a moved input is
		// accepted as stale, a moved structure is entity.ErrClothFormStructureMoved (nothing written).
		SaveTechCardClothForm(ctx context.Context, in entity.ClothFormSave) (entity.ClothFormResult, error)
		// PIECE FOLDS (0443). GetTechCardPieceFolds returns a card's fold lines in (piece, seq) order
		// with staleness resolved against the piece's fabric scopes (the seams' fingerprint).
		GetTechCardPieceFolds(ctx context.Context, techCardID int) ([]entity.TechCardPieceFold, error)
		// UpsertTechCardPieceFolds inserts or replaces folds by fold_key (rows not named are untouched)
		// and returns the card's full list plus the number written. Locks the card row FOR UPDATE
		// first, refuses a released card, never bumps lock_version; seq stays unique per piece, and a write
		// after which the steps' fold links read in reverse is refused (fold_order, 0444).
		UpsertTechCardPieceFolds(ctx context.Context, in entity.TechCardPieceFoldsWrite) ([]entity.TechCardPieceFold, int, error)
		// DeleteTechCardPieceFolds removes folds by fold_key (unknown keys are not an error) and
		// returns the card's full list plus how many rows went. Same lock and refusal as the upsert. The
		// steps that named a removed fold let go of it in the same transaction (0444).
		DeleteTechCardPieceFolds(ctx context.Context, techCardID int, foldKeys []string) ([]entity.TechCardPieceFold, int, error)
		// ReplaceTechCardPieceFolds deletes and upserts folds in one transaction, checks the final
		// result once, and returns the full list plus written and actually-deleted row counts.
		ReplaceTechCardPieceFolds(ctx context.Context, in entity.TechCardPieceFoldsReplace) ([]entity.TechCardPieceFold, int, int, error)
		// PIECE CLOTH (0499). Set keyed-upserts layer/interlining overrides; an empty entry deletes
		// its row. Both methods keep the rows outside lock_version and every card section digest.
		GetTechCardPieceCloth(ctx context.Context, techCardID int) ([]entity.TechCardPieceCloth, error)
		SetTechCardPieceCloth(ctx context.Context, in entity.TechCardPieceClothWrite) ([]entity.TechCardPieceCloth, error)
		// AddTechCardSeamDecisions appends what the technologist did with seam guesses
		// (tech_card_seam_decision): one immutable row each, in one statement. Never touches
		// tech_card_seam, never bumps lock_version, works on a released card. `in` must already have
		// passed entity.ValidateTechCardSeamDecisionsWrite (re-checked here). An unknown card returns
		// sql.ErrNoRows (callers map it to NotFound). Returns the number of rows written.
		AddTechCardSeamDecisions(ctx context.Context, in entity.TechCardSeamDecisionsWrite) (int, error)
		// SEAM HINTS (0440, unit-seams line F). Not card content: no lock_version, no released-card
		// refusal. Shapes are validated by the caller (internal/techcardseamhints).
		//
		// TechCardTechnicalMediaIDs returns which of ids are on the card's technical sheet
		// (tech_card_media category 'technical'); an unknown card is sql.ErrNoRows.
		TechCardTechnicalMediaIDs(ctx context.Context, techCardID int, ids []int) ([]int, error)
		// GetTechCardSeamHintRun reads the run of exactly (card, digest, schema version).
		GetTechCardSeamHintRun(ctx context.Context, techCardID int, digest string, schemaVersion int) (entity.TechCardSeamHintRun, bool, error)
		// LatestTechCardSeamHintRun reads the card's newest run of the schema version, any digest.
		LatestTechCardSeamHintRun(ctx context.Context, techCardID int, schemaVersion int) (entity.TechCardSeamHintRun, bool, error)
		// SaveTechCardSeamHintRun inserts a run or replaces the run of the same (card, digest,
		// schema version) in place (a forced rerun); never touches overrides. Returns the stored row.
		SaveTechCardSeamHintRun(ctx context.Context, run entity.TechCardSeamHintRun) (entity.TechCardSeamHintRun, error)
		// ListTechCardSeamHintOverrides reads the card's overrides (kind, hint_key order).
		ListTechCardSeamHintOverrides(ctx context.Context, techCardID int) ([]entity.TechCardSeamHintOverride, error)
		// SetTechCardSeamHintOverride upserts one override, or deletes it when State is empty; returns
		// the card's full list. An unknown card is sql.ErrNoRows.
		SetTechCardSeamHintOverride(ctx context.Context, o entity.TechCardSeamHintOverride) ([]entity.TechCardSeamHintOverride, error)
		// ListPieceCodeDictionary reads the owner's code dictionary («все карты»), code order.
		ListPieceCodeDictionary(ctx context.Context) ([]entity.PieceCodeDictionaryEntry, error)
		// SetPieceCodeDictionaryEntry upserts a row (Role non-empty) or deletes it (Role empty);
		// found=false after a delete.
		SetPieceCodeDictionaryEntry(ctx context.Context, e entity.PieceCodeDictionaryEntry) (entity.PieceCodeDictionaryEntry, bool, error)
		// ListTechCardSeamHintJoins reads every stored join row of the card under one store version
		// (0442), by op number, newest first.
		ListTechCardSeamHintJoins(ctx context.Context, cardID int, schemaVersion int) ([]entity.TechCardSeamHintJoin, error)
		// SaveTechCardSeamHintJoins upserts join rows per (card, op, op digest, version); an unknown card is
		// a foreign-key violation.
		SaveTechCardSeamHintJoins(ctx context.Context, rows []entity.TechCardSeamHintJoin) error
		// GetTechCardDerivedCostInputsDigest fingerprints the cost inputs the card's own write does
		// not carry — measured piece areas and the recipe's piece→fabric assignments (Ф-П). The write
		// path needs it to stamp a fresh COSTING approval over content it cannot see; the read path
		// computes the same token from data it already holds. Empty = neither exists.
		GetTechCardDerivedCostInputsDigest(ctx context.Context, techCardID int) (string, error)
		// Immutable release snapshots (task 11): a full JSON snapshot of the enriched read-model
		// frozen at each release, so a card's prior spec + planned cost survive re-open/re-release.
		SaveTechCardRelease(ctx context.Context, rel entity.TechCardRelease) error
		ListTechCardReleases(ctx context.Context, techCardID int) ([]entity.TechCardReleaseMeta, error)
		GetTechCardRelease(ctx context.Context, id int) (*entity.TechCardRelease, error)
		// AddTechCardIssue appends ONE issue row to a card and returns its id — the narrow filing
		// path behind AddTechCardIssue/the CONSTRUCTION review, NOT a leg of UpdateTechCard.
		//
		// IT IS SEPARATE FROM THE FULL WRITE BECAUSE IT MUST WORK ON A FROZEN CARD: a released card
		// refuses UpdateTechCard, and "this cannot be sewn as specified" is exactly the sort of
		// thing found after release. Issues sit outside the CONSTRUCTION digest, so one more row
		// cannot disturb a signature. raised_by is stamped BY THE CALLER from the auth context
		// (the store cannot know who is asking), and display_order is max+1 within the card, so a
		// newly filed issue lands at the end of the list rather than tied at position zero.
		AddTechCardIssue(ctx context.Context, techCardID int, issue entity.TechCardIssue) (int, error)
		// «Seen» marks on construction-audit findings (T9): outside UpdateTechCard, survive every
		// save and work on a released card. Mark upserts (same fingerprint keeps the first
		// who/when), unmark deletes; both idempotent. Matching to findings happens on read.
		ListTechCardFindingSeen(ctx context.Context, techCardID int) ([]entity.TechCardFindingSeen, error)
		MarkTechCardFindingSeen(ctx context.Context, techCardID int, findingKey, fingerprint, seenBy string) error
		UnmarkTechCardFindingSeen(ctx context.Context, techCardID int, findingKey string) error
		// Recently touched cards per account (home «recent techcards», 0485): outside UpdateTechCard,
		// stamped best-effort by the handler on GetTechCard and every tech-card write. Touch upserts
		// and trims to entity.RecentTechCardsKeep; list is latest first without obsolete/system cards.
		TouchTechCardRecent(ctx context.Context, accountID, techCardID int) error
		ListRecentTechCards(ctx context.Context, accountID, limit int) ([]entity.RecentTechCard, error)
		// Development (R&D) cost journal (task 14): append + delete + list rows at the tech-card
		// level (NOT full-replace); a period cost, never seeded into product.cost_price.
		AddTechCardDevExpense(ctx context.Context, e entity.TechCardDevExpense) (entity.TechCardDevExpense, error)
		DeleteTechCardDevExpense(ctx context.Context, id int) error
		ListTechCardDevExpenses(ctx context.Context, techCardID int) ([]entity.TechCardDevExpense, error)
		// КАТАЛОГ РАБОТ (виды операций, миграции 0329/0330). Пункты, их допустимые машинки и
		// синонимы поиска — данные, правящиеся ТОЛЬКО миграцией; глобальные дефолты свойств —
		// единственная таблица каталога с рантайм-записью (жест «запомнить как дефолт»).
		//
		// GetOperationWorkCatalog отдаёт каталог целиком, включая СНЯТЫЕ (retired) пункты: они
		// нужны для ЧТЕНИЯ старых строк шага, а прятать их — дело пикера.
		GetOperationWorkCatalog(ctx context.Context) ([]entity.OperationWork, error)
		GetOperationWorkDefaults(ctx context.Context) ([]entity.OperationWorkDefault, error)
		// SetOperationWorkDefault / DeleteOperationWorkDefault пишут и снимают ОДИН дефолт по ключу
		// (работа, поле). Реестр допустимых полей — entity, не хранилище: машинные и ВТО-настройки
		// запрещены по имени, потому что у них своя лестница наследования (0306).
		SetOperationWorkDefault(ctx context.Context, workToken, field, value string) error
		DeleteOperationWorkDefault(ctx context.Context, workToken, field string) error
		// ListOperationWorkSmvSamples — сырьё подсказки «в прошлый раз было столько-то»: шаги,
		// которые НАЗЫВАЮТ работу и несут норму времени. Победителя на каждую работу выбирает
		// entity.LatestOperationWorkSmv, а не запрос.
		ListOperationWorkSmvSamples(ctx context.Context) ([]entity.OperationWorkSmvSample, error)
		// AppendTechCardArchiveExportedEvent records one ZIP export in the card's auto-journal
		// (Ф1.5). Nothing else remembers it: the bucket object expires in days, the presigned link
		// in minutes, and an export does not touch the card — so without this row "was this style
		// ever sent out of the building" has no answer in the database at all.
		AppendTechCardArchiveExportedEvent(ctx context.Context, techCardID int, author, summary string) error
		// ListDesignQuizAnswers / SaveDesignQuizAnswers — the moodboard quiz answers (0389).
		// Save MERGES in one transaction (W-B1): upserts by question id, deletes the forget ids,
		// keeps every other stored row; entity.ErrDesignQuizTooManyAnswers when the result would
		// exceed maxStored; sql.ErrNoRows = no such card.
		ListDesignQuizAnswers(ctx context.Context, techCardID int) ([]entity.TechCardQuizAnswer, error)
		SaveDesignQuizAnswers(ctx context.Context, techCardID int, upserts []entity.TechCardQuizAnswer, forget []string, maxStored int, actor string) ([]entity.TechCardQuizAnswer, error)
		// OpenDesignQuizSession / GetOpenDesignQuizSession / CloseDesignQuizSession — the card's last
		// generated quiz list (0394, 64-DEFERRED E2). Open closes the previous open one in the same
		// transaction (sql.ErrNoRows = no such card); Get answers nil when none is open; Close is a
		// no-op without one.
		OpenDesignQuizSession(ctx context.Context, techCardID int, family string, questions []entity.DesignQuizQuestion, actor string) error
		GetOpenDesignQuizSession(ctx context.Context, techCardID int) (*entity.DesignQuizSession, error)
		CloseDesignQuizSession(ctx context.Context, techCardID int) error
		// CreateTechCardImportRow records ONE uploaded import archive (Ф2.5, migration 0336): where
		// its bytes went in the bucket, what its manifest said, and the colourway payload the much
		// later "create colourways from the archive" step needs after the bucket object has expired.
		// It writes only the columns the UPLOAD knows — tech_card_id, report and the commit's
		// timestamps belong to the write path.
		//
		// archiveManifest is manifest.json VERBATIM, never a re-marshal: an archive of a newer MINOR
		// carries fields this server has no member for, encoding/json drops them silently, and the
		// row would then show a shorter manifest than the one that arrived under the label "what was
		// in the ZIP at upload". colorwaysPayload is nil when the archive carried no colorways.json.
		CreateTechCardImportRow(ctx context.Context, importID, objectKey string, archiveManifest, colorwaysPayload []byte, importedBy string) error
		// ImportTechCardArchive writes ONE imported archive in ONE transaction (Ф3.2): a NEW tech
		// card — never an update, whatever the style number says — plus its children, its size
		// chart and grade rule, its markers, its measured piece areas, its assembly bill, the
		// journal entry saying where it came from, and the commit stamp on the tech_card_import
		// row. Returns the new card's id.
		//
		// The card is forced to DRAFT with its sign-offs dropped before the first INSERT: the
		// create pipeline COERCES supplied sign-offs into fresh ones stamped with the importing
		// operator's name rather than refusing them, so handing it none is the only defence that
		// does not rest on the exporter's manners.
		//
		// entity.ErrImportAlreadyCommitted when that import_id has already produced a card (the
		// double-click race, closed by claiming the row inside the transaction); sql.ErrNoRows when
		// there is no such import_id. A UNIQUE violation on style_number comes out AS IT IS:
		// retrying inside a SERIALIZABLE transaction would re-run every write above it, so the
		// caller picks a new number and calls again.
		ImportTechCardArchive(ctx context.Context, in entity.TechCardArchiveImport) (int, error)
		// GetTechCardImportByImportID returns one upload row by its ULID — the state carried
		// between the dry run and the commit. sql.ErrNoRows when there is none.
		GetTechCardImportByImportID(ctx context.Context, importID string) (entity.TechCardArchiveImportRecord, error)
		// GetTechCardImportReport returns the LATEST import a card came from, so the card can say
		// «this arrived as an archive, and here is what did not fit». sql.ErrNoRows for a card
		// nobody imported, which is every card anybody typed by hand.
		GetTechCardImportReport(ctx context.Context, techCardID int) (entity.TechCardArchiveImportRecord, error)
		// AcknowledgeTechCardImport closes the «imported» banner on a card. Idempotent by
		// construction — the guard is `acknowledged_at IS NULL`, so a second click writes nothing
		// and the stamp keeps the moment the report was actually read.
		AcknowledgeTechCardImport(ctx context.Context, techCardID int) error
		// ExpireStaleTechCardImports moves every still-'uploaded' import row created before
		// olderThan to 'expired' and returns how many moved (Ф5.1). The background cleanup calls
		// it on the same tick that deletes the aged-out bucket objects, with the SAME cutoff: the
		// two halves state one fact, and a row that still says "uploaded" after its archive's
		// bytes are gone is an operator pressing commit onto a 404.
		//
		// 'committed' and 'failed' rows are never touched — the first is a card's provenance,
		// the second a hand-set quarantine (no code path writes 'failed'; a rolled-back commit
		// leaves the row 'uploaded' deliberately, see entity.TechCardImportStatusFailed).
		ExpireStaleTechCardImports(ctx context.Context, olderThan time.Time) (int64, error)
		// ApplyImportedColorwayPieceMaterials writes ONE colourway's piece→cloth mapping onto an
		// imported card (Ф6.2), resolving pieces and BOM lines by the stable line keys the archive
		// carried verbatim. A full replace SCOPED TO THAT COLOURWAY — never the card save's clear,
		// which wipes every colour's mapping.
		//
		// Every key is promised to exist by the caller (it holds the card's key sets and reports
		// what it filtered out), so a key that names nothing here is an error and not a dropped row.
		ApplyImportedColorwayPieceMaterials(ctx context.Context, techCardID, colorwayID int,
			rows []entity.TechCardArchivePieceMaterial) error
		// StampTechCardImportReport replaces the stored report of an ALREADY COMMITTED import
		// (Ф6.2: the colourway lines stop saying «not created» once they are). Guarded on
		// status='committed'; it cannot touch tech_card_id, which is the commit's alone.
		StampTechCardImportReport(ctx context.Context, importID string, report []byte) error
	}

	// ProductionRuns is the production-run (партия) repository: the run header + per-size
	// planned/received/defect grid, with the planned unit cost snapshotted at plan time.
	ProductionRuns interface {
		CreateProductionRun(ctx context.Context, r *entity.ProductionRunInsert) (int, error)
		// UpdateProductionRun expects the incoming cost articles UNFOLDED: it preserves each
		// unchanged article's stored amount_base under the run lock, then folds the rest with fx.
		// expectedLockVersion carries PRESENCE (entity.LockGuard): a supplied version is enforced
		// even at 0, and only an absent one keeps the legacy last-write-wins.
		UpdateProductionRun(ctx context.Context, id int, r *entity.ProductionRunInsert, expectedLockVersion entity.LockGuard, fx dto.CostingFx) error
		// UpdateProductionRunPreservingCosts performs the same update but reloads and carries stored
		// cost articles under the run's FOR UPDATE lock, for callers without costing write access.
		UpdateProductionRunPreservingCosts(ctx context.Context, id int, r *entity.ProductionRunInsert, expectedLockVersion entity.LockGuard) error
		DeleteProductionRun(ctx context.Context, id int) error
		GetProductionRun(ctx context.Context, id int) (*entity.ProductionRun, error)
		ListProductionRuns(ctx context.Context, limit, offset int, filter entity.ProductionRunListFilter) ([]entity.ProductionRun, int, error)
		// CleanupExpiredCommandIdempotency purges command_idempotency rows past the 90-day replay
		// window (bounded per call; storefrontcleanup ticks it).
		CleanupExpiredCommandIdempotency(ctx context.Context) (int64, error)
		// PostProductionRunReceipt is the atomic receiving command (Phase 4, receipt v1, final-only):
		// one transaction records the immutable receipt + counted lines (addressed by the plan lines'
		// line_key, resolved under the run lock), stamps the counts onto the plan grid, books good
		// units into product stock (or params.OutputMaterialID's warehouse for an auxiliary run),
		// freezes the run's actual unit cost on the receipt, optionally seeds cost_price, transitions
		// the run to received, and writes the idempotency record. A retry with the same key and hash
		// replays the original result (Replayed=true); the same key with a different hash returns
		// entity.ErrIdempotencyConflict. The receipt row is the accounting outbox the posting worker
		// consumes.
		PostProductionRunReceipt(ctx context.Context, params entity.PostProductionRunReceiptParams) (*entity.PostProductionRunReceiptResult, error)
		// ReverseProductionRunReceipt undoes ONE receipt in a single transaction (Phase 6): stock
		// back out (full shortfall list on refusal — never negative, sold units never stolen),
		// rollups subtracted, scoped accounting compensation (Dr WIP / Cr FG; the manual/AP
		// capitalisation stays), reversal linkage in the receipt history, cost_price rollback for
		// products the run still claims, run status recomputed, production_run_event recorded.
		// The run lock is the idempotency guard: an already-reversed receipt returns
		// entity.ErrProductionRunReceiptAlreadyReversed.
		ReverseProductionRunReceipt(ctx context.Context, params entity.ReverseProductionRunReceiptParams) (*entity.ReverseProductionRunReceiptResult, error)

		// НАСТИЛЫ (Ф4, migration 0281). Deliberately THREE commands of their own rather than a field
		// of the run's payload: a full replace of the run's children on every run save is what killed
		// production_run_marker (0119, dropped by 0243), and UpdateProductionRun stays unable to touch
		// a lay because it does not know lays exist.
		//
		// SaveLay addresses EXACTLY ONE lay by its key: a lay the payload does not mention is not
		// touched, and only DeleteLay removes one. Inside that lay the sections are diffed by
		// section_key — a section whose ply count changed keeps its id, so Ф5б can hang the
		// consumption fact and the cutting receipt off it. expectedLockVersion is enforced by
		// PRESENCE: an absent token on an existing lay is entity.ErrProductionRunLayConflict, with no
		// legacy opt-out. reaffirm recomputes the quantity snapshot without a section edit; a
		// note-only save leaves it (and the stale badge) alone.
		SaveLay(ctx context.Context, runID int, ins entity.ProductionRunLayInsert,
			expectedLockVersion entity.LockGuard, reaffirm bool, username string) (entity.ProductionRunLay, error)
		// DeleteLay removes one lay and its sections. entity.ErrProductionRunLayNotFound when the run
		// does not hold that key.
		DeleteLay(ctx context.Context, runID int, layKey string) error
		// ListLays returns the run's whole lay plan. Applicable=false (with a reason) for an auxiliary
		// card — stated explicitly, because an empty list reads as an invitation to build one.
		ListLays(ctx context.Context, runID int) (entity.ProductionRunLayList, error)
		// ListMeasuredLayCandidates returns every настил ACROSS RUNS that carries a consumption fact
		// and whose tech card names the given article anywhere — the input the cutting-coefficient
		// calibration (Ф5б.3) medians over.
		//
		// «CANDIDATES» IS A PROMISE ABOUT WHAT IT DOES NOT DO. A настил does not store material_id: it
		// stores (colourway, BOM slot), and the article behind that pair is resolved by exactly one
		// function, dto.LayArticleMaterialId — the colourway's pin when it has one, the slot's default
		// otherwise. A SQL filter on the slot's material_id would drop every lay whose colourway pinned
		// a different cloth, quietly and plausibly. So the query only bounds the work (cards that name
		// the article NOWHERE cannot resolve to it for any lay) and the caller decides lay by lay.
		//
		// Sections ARE loaded (the plan is Σ marker length × plies); the quantity snapshot is NOT —
		// staleness is a per-run comparison and this list crosses runs.
		//
		// The selection is CAPPED to the `limit` freshest measurements (правки ревью T7в2, MAJOR 5) —
		// an unbounded scan cost a sequential card+markers load per lay of a popular article. The
		// second return value is how many candidates exist IN TOTAL, so the caller can state the
		// window in its answer instead of implying the median saw everything.
		ListMeasuredLayCandidates(ctx context.Context, materialID, limit int) ([]entity.ProductionRunLayFact, int, error)

		// ПРИЁМКА КРОЯ (Ф5б.5, migration 0287). Two numbers per pair (настил, размер) — выкроено and
		// принято в пошив — inserted BETWEEN production_run_line's planned_qty and received_qty,
		// which these methods only ever READ. Re-meaning the existing fields would open a double
		// ledger where «принято в пошив» and «сдано готовым» drift apart under one name.
		//
		// Unlike a настил, a receipt is accepted on a TERMINAL run: a настил is a plan and rewriting
		// a finished run's plan rewrites history, while a receipt is a report of what happened at the
		// cutting table — and cutting precedes sewing, which precedes receiving. The numbers are
		// never validated against each other or against the plan: overcutting is legitimate, and the
		// discrepancy is carried to the reader rather than refused.
		//
		// SaveCutReceipt upserts ONE pair (настил addressed by lay_key, размер) and leaves every
		// other pair alone — a pair the payload does not mention is not touched.
		SaveCutReceipt(ctx context.Context, runID int, layKey string,
			ins entity.ProductionRunCutReceiptInsert, username string) (entity.ProductionRunCutReceipt, error)
		// DeleteCutReceipt removes the count of ONE pair — the only way to say «this size was never
		// on this настил», which a row of zeroes cannot say.
		// entity.ErrProductionRunCutReceiptNotFound when the pair holds no receipt.
		DeleteCutReceipt(ctx context.Context, runID int, layKey string, sizeID int) error
		// ListCutReceipts returns every receipt of the run across all of its настилы. By run and not
		// by настил: the cutting room reconciles заказанное against выкроенное for the whole run at
		// once. The rows carry NO planned/received quantity — those are per (колорвей, размер) while
		// a receipt is per (настил, размер), and one colourway legitimately has several настилы, so
		// copying the order onto each of their rows would make any sum over receipts double it.
		ListCutReceipts(ctx context.Context, runID int) ([]entity.ProductionRunCutReceipt, error)

		// ПУБЛИЧНЫЙ НАРЯД (production_run_pack_access, 0293) — прогонный близнец карточного вьюера
		// выкроек: одна ссылка-капабилити на бумаге открывает манифест партии без JWT
		// (/api/rp/{token}, internal/runpackaccess). Токен скоупа 'r' резолвится ТОЛЬКО через эти
		// методы и никогда через карточные или объектные (числовые диапазоны id пересекаются, а
		// означают разное).
		//
		// EnsureRunPackAccess создаёт строку лениво (epoch 1, без срока), не трогая существующее
		// состояние; GetRunPackAccess отдаёт sql.ErrNoRows, когда строки нет.
		EnsureRunPackAccess(ctx context.Context, runID int) (*entity.ProductionRunPackAccess, error)
		GetRunPackAccess(ctx context.Context, runID int) (*entity.ProductionRunPackAccess, error)
		// RecordRunPackAccess сворачивает отложенную пачку счётчиков доступа в строки.
		RecordRunPackAccess(ctx context.Context, counts map[int]int64, last map[int]time.Time) error
		// GetRunPack — узкое чтение под манифест наряда: строка прогона БЕЗ денежных колонок и без
		// дочерних коллекций (затраты, движения, приёмки, события, сверка), плюс стиль, фабрика,
		// номер релиза и плановый грид с именами. sql.ErrNoRows, когда прогона нет.
		GetRunPack(ctx context.Context, runID int) (*entity.RunPack, error)
		// GetRunPackMarkerSizes читает состав набора раскладок (размер × количество в одном слое)
		// одним запросом — краткая разбивка настила в наряде.
		GetRunPackMarkerSizes(ctx context.Context, markerIDs []int) (map[int][]entity.RunPackMarkerSize, error)
	}

	// Samples is the sample (сэмпл) repository (new-flow NF-04): a sewn prototype of a style, with
	// a cost composed on read from material issues + the dev-expense journal.
	Samples interface {
		AddSample(ctx context.Context, sm *entity.SampleInsert) (int, error)
		UpdateSample(ctx context.Context, id int, sm *entity.SampleInsert, expectedLockVersion int) error
		// EvaluateSampleDeletion — сухой прогон удаления: вердикт без единой записи (его читает
		// диалог подтверждения). Второе значение — статус «списан»: он не меняет вердикт, но
		// меняет выход из него, потому что складу запрещён возврат материала по списанному семплу.
		EvaluateSampleDeletion(ctx context.Context, id int) (*entity.SampleDeletionVerdict, bool, error)
		// DeleteSample удаляет семпл, пере-проверив тот же вердикт ВНУТРИ транзакции. Вердикт
		// возвращается всегда, когда посчитан, — и на успехе, и рядом с entity.ErrSampleNotDeletable.
		DeleteSample(ctx context.Context, id int) (*entity.SampleDeletionVerdict, bool, error)
		GetSampleById(ctx context.Context, id int) (*entity.Sample, error)
		// ListSamples lists samples; techCardID <= 0 spans all styles (cross-style queue), and
		// status/purpose are optional string filters ("" = any).
		ListSamples(ctx context.Context, limit, offset int, orderFactor entity.OrderFactor, techCardID int, status, purpose string) ([]entity.Sample, int, error)
		// Substitutions (§2.7): dev-time material deviations recorded on a sample (Q2: never COGS).
		AddSampleSubstitution(ctx context.Context, sub *entity.SampleSubstitutionInsert) (int, error)
		ListSampleSubstitutions(ctx context.Context, sampleID int) ([]entity.SampleSubstitution, error)
		DeleteSampleSubstitution(ctx context.Context, id int) error
	}

	// MaterialStock is the material warehouse (new-flow NF-01): the maintained on-hand balance +
	// moving-average unit cost per catalog material, and the append-only movement ledger. Distinct
	// from Inventory (which is the finished-goods valuation metrics of task 16).
	MaterialStock interface {
		ReceiveMaterialStock(ctx context.Context, ins entity.MaterialReceiptInsert) (entity.MaterialMovement, error)
		ReceiveMaterialStockBatch(ctx context.Context, ins entity.MaterialReceiptBatchInsert) ([]entity.MaterialMovement, error)
		IssueMaterialStock(ctx context.Context, ins entity.MaterialIssueInsert) (entity.MaterialMovement, error)
		BatchIssueMaterialStock(ctx context.Context, ins entity.MaterialBatchIssueInsert) ([]entity.MaterialMovement, error)
		AdjustMaterialStock(ctx context.Context, ins entity.MaterialAdjustInsert) (entity.MaterialMovement, error)
		GetMaterialStock(ctx context.Context, materialID int) (*entity.MaterialStock, error)
		ListMaterialStock(ctx context.Context, filter entity.MaterialStockFilter) ([]entity.MaterialStockRow, error)
		ListMaterialMovements(ctx context.Context, limit, offset int, filter entity.MaterialMovementFilter) ([]entity.MaterialMovement, int, error)
		ConvertMaterialStock(ctx context.Context, ins entity.MaterialConversionInsert) (*entity.MaterialConversion, error)
		GetMaterialConversion(ctx context.Context, id int) (*entity.MaterialConversion, error)
		GetMaterialConversionsByIds(ctx context.Context, ids []int) ([]entity.MaterialConversion, error)
		ShrinkMaterialLot(ctx context.Context, ins entity.MaterialLotShrinkInsert) (*entity.MaterialLotShrinkResult, error)
		// UpsertPackagingBom full-replaces the global packaging recipe consumed on ship (gap-07 v2 B).
		UpsertPackagingBom(ctx context.Context, items []entity.PackagingBomItem) error
		// ListPackagingBom returns the packaging recipe joined with material name/unit.
		ListPackagingBom(ctx context.Context) ([]entity.PackagingBomItem, error)
		// ConsumePackagingForOrder writes off packaging for a shipped order and closes its reservation
		// claims, idempotently (PK guard). A short material never fails the ship; a re-ship tries it again.
		ConsumePackagingForOrder(ctx context.Context, orderID int, username string) ([]entity.MaterialMovement, error)
		// ReservePackagingForOrder soft-reserves an order's packaging at placement (S22): resolves the
		// per-material requirement from the card's packaging items and appends idempotent 'reserve' claims. Never
		// blocks — an oversell is surfaced via available, not refused.
		ReservePackagingForOrder(ctx context.Context, orderID int, username string) error
		// ReleasePackagingForOrder closes an order's open packaging claims with 'release' rows (cancel/
		// refund) — the soft hold is returned without any physical writeoff. Idempotent.
		ReleasePackagingForOrder(ctx context.Context, orderID int, username string) error
		// MaterialAvailable returns a material's on_hand, open-reserved and available (on_hand − reserved).
		// Since 0286 "reserved" folds BOTH owners of the ledger — orders holding packaging and runs
		// holding fabric — because the reader sums by material without asking who owns the claim.
		MaterialAvailable(ctx context.Context, materialID int) (entity.MaterialAvailability, error)
		// SetRunMaterialReservations makes a production run's open fabric claims equal `required`
		// (Ф5б.4): the hold placed when the run is created (requirement from the NORM) and the
		// correction when the lays displace that norm are the SAME call with different numbers. A
		// correction is release + reserve of the next generation, never an update, so `available`
		// moves by exactly the difference. `required` is the OUTSTANDING need — gross requirement
		// minus what is already issued, which has physically left on_hand. Idempotent.
		SetRunMaterialReservations(ctx context.Context, runID int, required map[int]entity.RunMaterialRequirement, username string) error
		// ReleaseRunReservations closes every open fabric claim of a run. Called automatically when a
		// run is closed or cancelled; exposed for an operator freeing an abandoned run's cloth by hand.
		ReleaseRunReservations(ctx context.Context, runID int, username string) error
		// ListMaterialReservations returns every OPEN claim on a material — both owners, with the
		// claim's age — oldest first. This is the answer to "the cloth reads short, who is holding it":
		// a run parked in `planned` since March is a legitimate, and visible, hold.
		ListMaterialReservations(ctx context.Context, materialID int) ([]entity.MaterialReservationClaim, error)
		// LotAvailable returns one lot's remaining minus the open claims naming that lot (Ф5б.6, Р7).
		// Asked ONLY by the recut check — a recut must come out of the same dye lot as the original
		// cut. Deliberately not folded into MaterialAvailable: the general question is about the
		// material, and answering it per roll would refuse a run holding plenty across several rolls.
		LotAvailable(ctx context.Context, lotID int) (entity.MaterialLotAvailability, error)
		// ListPackagingRecipe returns every packaging recipe (all scopes) joined with material name/unit.
		ListPackagingRecipe(ctx context.Context) ([]entity.PackagingRecipe, error)
		// ResolveOrderPackaging returns the packaging materials an order needs (product → style → global),
		// joined with material name/unit, for the read-only packer packing spec (WS7 scope 3).
		ResolveOrderPackaging(ctx context.Context, orderID int) ([]entity.OrderPackingSpecPackaging, error)
		// UpsertPackagingRecipe full-replaces one scope target's recipe lines (the whole global set, or
		// one style's set, or one product's set).
		UpsertPackagingRecipe(ctx context.Context, scope entity.PackagingRecipeScope, techCardID, productID sql.NullInt32, items []entity.PackagingRecipeInsert, username string) error
		// ListMaterialLots returns a material's structured lots / rolls (gap-07 v2 D), active-only unless
		// includeArchived. Traceability registry; valuation stays moving-average.
		ListMaterialLots(ctx context.Context, materialID int, includeArchived bool) ([]entity.MaterialLot, error)
		// NarrowestMeasuredLotWidths returns, per material, the narrowest MEASURED ROLL width among the
		// lots that still have stock (Ф6.2). A material with no measured, non-empty lot is ABSENT from
		// the map — «nobody measured it» is not «it matches the nominal», and the readiness gate falls
		// back to the catalogue width on an absent key rather than inventing one. кромка is NOT
		// subtracted here; the comparison rule needs the raw figure to show its arithmetic.
		NarrowestMeasuredLotWidths(ctx context.Context, materialIDs []int) (map[int]decimal.NullDecimal, error)
	}

	// Accounting is the double-entry general ledger (docs/plan-accounting/). The ledger is a DERIVED,
	// append-only projection of existing operational facts (orders, material movements, production
	// runs, opex) plus manual entries; base currency is EUR (reads total_settled_base, never
	// total_price_eur — CLAUDE.md "two EUR figures"). CreateJournalEntry is the single write path and
	// never opens its own transaction — callers (the acctposting worker and the manual-entry admin
	// handlers) wrap it in repo.Tx so the entry header and its lines commit atomically.
	Accounting interface {
		ContextStore

		// --- chart of accounts ---
		ListAccounts(ctx context.Context, includeArchived bool) ([]entity.AcctAccount, error)
		CreateAccount(ctx context.Context, in entity.AcctAccountInsert) (int, error)
		// UpdateAccountName renames a custom account; code and section are immutable, and a system
		// account cannot be renamed by code (ErrAcctSystemAccount).
		UpdateAccountName(ctx context.Context, code, name string) error
		// SetAccountArchived archives/unarchives a custom account; a system account (is_system) cannot
		// be archived (ErrAcctSystemAccount).
		SetAccountArchived(ctx context.Context, code string, archived bool) error

		// --- journal ---
		// CreateJournalEntry is the ONLY write path into the journal (both automated posting and manual
		// entries). It validates: >= 2 lines, each amount > 0, Σdebit == Σcredit (ErrAcctUnbalanced),
		// accounts exist and are not archived (ErrAcctUnknownAccount / ErrAcctArchivedAccount), and the
		// occurred_at period is open (ErrAcctPeriodClosed). Idempotent on (source_type, source_key): a
		// duplicate returns the existing id with alreadyExists=true and no error (the upsert pattern).
		CreateJournalEntry(ctx context.Context, in entity.AcctJournalEntryInsert) (id int, alreadyExists bool, err error)
		// ReverseJournalEntry posts a mirror entry (sides swapped) in the currently open period
		// (occurred_at = the original's date if still open, else today), source_type='reversal',
		// source_key='rev:'+<origID>, and sets the original's reversed_by. Reversing an already-reversed
		// entry → ErrAcctAlreadyReversed; reversing a reversal → ErrAcctCannotReverseReversal.
		ReverseJournalEntry(ctx context.Context, entryID int, reason, adminUsername string) (int, error)

		ListJournalEntries(ctx context.Context, f entity.AcctEntryFilter) ([]entity.AcctJournalEntry, int, error)
		GetJournalEntry(ctx context.Context, id int) (*entity.AcctJournalEntryFull, error)
		// GetLiveProductionReceiveEntry returns the receipt's live (un-reversed) production_receive
		// entry with lines, or nil when none exists. Key families mirror ListUnpostedReceipts. The
		// reversal command sizes its scoped compensation from it.
		GetLiveProductionReceiveEntry(ctx context.Context, receiptID, runID int) (*entity.AcctJournalEntryFull, error)
		// EntryExistsBySource is an O(1) (source_type, source_key) unique-index existence lookup
		// (uniq_acct_entry_source) — e.g. the refund worker's "has the sale been posted?" check.
		EntryExistsBySource(ctx context.Context, sourceType entity.AcctSourceType, sourceKey string) (bool, error)

		// GetOrderPostingState reports one order's delivered-chain posting state (which entries exist,
		// whether an order_delivered event was enqueued) and the exact outstanding 2090 / 1140 balances
		// the delivered sale must drain (phase 2, wave 2).
		GetOrderPostingState(ctx context.Context, orderUUID string) (entity.AcctOrderPostingState, error)

		// --- periods ---
		// EnsurePeriodOpen lazily creates the period row for month and returns ErrAcctPeriodClosed if it
		// exists and is closed.
		EnsurePeriodOpen(ctx context.Context, month time.Time) error
		ClosePeriod(ctx context.Context, month time.Time, adminUsername string) error
		ReopenPeriod(ctx context.Context, month time.Time, adminUsername string) error
		ListPeriods(ctx context.Context) ([]entity.AcctPeriod, error)

		// --- outbox / checkpoints (used by producers and the posting worker) ---
		// EnqueueEvent marshals ev.Payload (any → JSON) itself; a marshal error is returned (a producer
		// in a hot Tx must propagate it). A duplicate (event_type, source_key) is a no-op.
		EnqueueEvent(ctx context.Context, ev entity.AcctEventInsert) error
		// ListPendingEvents returns events with processed_at IS NULL AND (next_retry_at IS NULL OR
		// next_retry_at <= NOW()), ordered by id, up to limit.
		ListPendingEvents(ctx context.Context, limit int) ([]entity.AcctEvent, error)
		MarkEventProcessed(ctx context.Context, id int64) error
		// MarkEventFailed bumps attempts, records errMsg and sets next_retry_at = NOW() + retryAfter.
		MarkEventFailed(ctx context.Context, id int64, errMsg string, retryAfter time.Duration) error
		// MarkEventNeedsReview terminally disposes an event (processed) but flags it needs_review so
		// ClosePeriod blocks the month until an operator clears it (H-1/H-2/B-5).
		MarkEventNeedsReview(ctx context.Context, id int64, reason string) error
		// ReprocessAcctEvent resets an event (clears processed/needs_review/attempts/backoff) to retry.
		ReprocessAcctEvent(ctx context.Context, id int64) error
		// ResolveAcctEvent clears needs_review (handled manually), keeping the processed/audit record.
		ResolveAcctEvent(ctx context.Context, id int64) error
		// ListEventsNeedingReview returns needs_review events, oldest first, up to limit.
		ListEventsNeedingReview(ctx context.Context, limit int) ([]entity.AcctEvent, error)
		// CountEventsNeedingReviewInPeriod counts needs_review events with occurred_at in [from,to).
		CountEventsNeedingReviewInPeriod(ctx context.Context, from, to string) (int, error)
		// GetCheckpoint returns the pull-source cursor; a missing row is NOT an error — it returns the
		// zero AcctCheckpoint (the worker treats it as last_id=0 / last_ts=accounting.start_date).
		GetCheckpoint(ctx context.Context, source string) (entity.AcctCheckpoint, error)
		SetCheckpoint(ctx context.Context, source string, lastID sql.NullInt64, lastTS sql.NullTime) error

		// --- reports (contracts in docs/plan-accounting/06-reports.md; filled in step 7) ---
		GetTrialBalance(ctx context.Context, from, to time.Time) (*entity.AcctTrialBalance, error)
		GetProfitLoss(ctx context.Context, from, to time.Time) (*entity.AcctProfitLoss, error)
		GetBalanceSheet(ctx context.Context, asOf time.Time) (*entity.AcctBalanceSheet, error)
		GetAccountLedger(ctx context.Context, code string, f entity.AcctLedgerFilter) (*entity.AcctAccountLedger, error)
		GetReconciliation(ctx context.Context, from, to time.Time) (*entity.AcctReconciliation, error)

		// --- VAT filing exports (phase 2, wave 1; source-type-agnostic, aggregated by vat_regime over
		//     the payment period — docs/plan-accounting-phase2/01-wave1-vat.md §1.5) ---
		GetVatReturnPL(ctx context.Context, month time.Time) (*entity.AcctVatReturnPL, error)
		GetOssReturn(ctx context.Context, quarterStart time.Time) (*entity.AcctOssReturn, error)
		// VatSalesEvidence returns per-order sales rows for the JPK_V7M sales register (SprzedazWiersz),
		// for the regimes the Polish register declares (pl_domestic/wdt/export).
		VatSalesEvidence(ctx context.Context, month time.Time) ([]entity.AcctVatSalesRow, error)
		// GetUkVatReturn aggregates the quarter's UK VAT figures (9-box MTD) for the uk_stock_domestic
		// regime — a separate jurisdiction, never folded into the Polish net payable.
		GetUkVatReturn(ctx context.Context, quarterStart time.Time) (*entity.AcctUkVatReturn, error)
		// Filing-currency variants (statutory review 13): PLN for the Polish JPK set, GBP for the
		// UK return, converted per transaction at the D-1 daily reference rate; they FAIL when a
		// needed rate is missing rather than silently misstating a filing.
		GetVatReturnPLFiling(ctx context.Context, month time.Time) (*entity.AcctVatReturnPL, error)
		VatSalesEvidenceFiling(ctx context.Context, month time.Time) ([]entity.AcctVatSalesRow, error)
		VatPurchaseEvidenceFiling(ctx context.Context, month time.Time) ([]entity.AcctVatPurchaseRow, error)
		GetVatUe(ctx context.Context, month time.Time) (*entity.AcctVatUe, error)
		GetUkVatReturnFiling(ctx context.Context, quarterStart time.Time) (*entity.AcctUkVatReturn, error)
		// GetFrs105Accounts re-groups the ledger into FRS 105 micro-entity line items (Income Statement +
		// SoFP) over [from, to) — a base-currency DRAFT (not GBP / entity-isolated).
		GetFrs105Accounts(ctx context.Context, from, to time.Time) (*entity.AcctFrs105Accounts, error)
		// GetCashFlowStatement is the indirect-method cash-flow statement over [from, to) (wave 5, §5.1):
		// net profit + non-cash add-backs + balance-sheet deltas, reconciled against the actual cash balance.
		GetCashFlowStatement(ctx context.Context, from, to time.Time) (*entity.AcctCashFlowStatement, error)
		// GetFinancialHealth computes the financial-health ratio set over [from, to) (wave 5, §5.2) from the
		// ledger (money) plus operational unit counts from metrics (labelled by source).
		GetFinancialHealth(ctx context.Context, from, to time.Time) (*entity.AcctFinancialHealth, error)
		// Fixed-asset register + straight-line depreciation (posts Dr 6370 / Cr 1225 per asset-month).
		CreateFixedAsset(ctx context.Context, in entity.FixedAssetInsert) (int, error)
		ListFixedAssets(ctx context.Context) ([]entity.FixedAsset, error)
		PostDepreciationDue(ctx context.Context, upTo time.Time) (posted int, skipped int, err error)
		// AccrueCorporationTax posts CT on the period's pre-tax profit (Dr 8010 / Cr 2050); idempotent
		// per period. Returns the CT accrued and whether it already existed.
		AccrueCorporationTax(ctx context.Context, from, to time.Time, ratePct decimal.Decimal) (decimal.Decimal, bool, error)

		// --- fact reads for the posting worker (the accounting store reads other domains' tables
		//     directly, the internal/store/metrics precedent; SQL in 09-implementation-notes.md §9.2) ---
		GetOrderFactsForPosting(ctx context.Context, orderUUID string) (*entity.AcctOrderFacts, error)
		// GetVatRatesFor returns the vat_rate percent of each present ISO alpha-2 code (phase 2, wave 1);
		// an absent country is simply missing from the map, so the worker can skip the order with a "vat
		// rate missing" alert rather than post a zero rate (07 §7.4.14).
		GetVatRatesFor(ctx context.Context, codes []string) (map[string]decimal.Decimal, error)
		// SetOrderVatRegime snapshots the resolved VAT regime onto customer_order.vat_regime; the worker
		// calls it in the same tx as the order-sale entry (§1.3).
		SetOrderVatRegime(ctx context.Context, orderUUID, regime string) error
		ListUnpostedMovements(ctx context.Context, afterID int64, startDate time.Time, limit int) ([]entity.AcctMovementFacts, error)
		// ListUnpostedReceipts returns production receipts (Phase 4: the accounting unit of a receive)
		// received on/after startDate with posting_status='pending', no reversal linkage, and no live
		// production_receive entry under either the 'receipt:<id>' family or the legacy '<run_id>'
		// family. Oldest first. Dead-lettered receipts are excluded (they alerted; period close still
		// sees them).
		ListUnpostedReceipts(ctx context.Context, startDate time.Time, limit int) ([]entity.AcctReceiptRef, error)
		// GetReceiptFactsForPosting assembles the production-receive fact set for one receipt: the
		// run's costs and material issues (P1, run-scoped — v1 receipts are final-only) plus the
		// receipt's own received_at and good-quantity total.
		GetReceiptFactsForPosting(ctx context.Context, receiptID int) (*entity.AcctRunFacts, error)
		// LockReceiptForPosting takes the receipt's row lock inside the worker's posting tx and
		// reports whether the receipt was scope-reversed meanwhile — posting must then be skipped
		// (the reversal already took the goods out of stock).
		LockReceiptForPosting(ctx context.Context, receiptID int) (reversed bool, err error)
		// MarkReceiptPosted stamps posting_status='posted' plus what the live entry capitalised
		// (Cr 2010) and relieved (Dr 1130); called in the same tx as the entry insert. A no-op on
		// a scope-reversed receipt (backstop to LockReceiptForPosting).
		MarkReceiptPosted(ctx context.Context, receiptID int, manualBase, fgBase decimal.Decimal) error
		// MarkReceiptPostedFromEntry marks posted with amounts recovered from an existing live
		// entry's lines (the worker's raced path).
		MarkReceiptPostedFromEntry(ctx context.Context, receiptID, entryID int) error
		// MarkReceiptSkipped stamps last_skipped_at = now: the worker rebuilt the receipt and got a
		// clean "nothing to post". The receipt stays pending (transient empties self-heal) but drops
		// behind never-skipped receipts in the scan order and out of the stuck-pending gauge while
		// the stamp is fresh.
		MarkReceiptSkipped(ctx context.Context, receiptID int) error
		// RecordReceiptPostingFailure increments posting_attempts, stores the error, and flips the
		// receipt to dead_letter once attempts reach maxAttempts — reporting whether it did.
		RecordReceiptPostingFailure(ctx context.Context, receiptID int, errMsg string, maxAttempts int) (deadLettered bool, err error)
		// CountReceiptPostingBacklog reports pending receipts received in [startDate, olderThan) —
		// stuck work; the lower bound excludes 0231's legacy backfills, which the scan never drains —
		// and the number of dead-lettered receipts (operator attention required).
		CountReceiptPostingBacklog(ctx context.Context, startDate, olderThan time.Time) (pending int, deadLettered int, err error)
		ListChangedOpexMonths(ctx context.Context, afterTS time.Time) ([]time.Time, error)
		GetOpexMonthFacts(ctx context.Context, month time.Time) ([]entity.AcctOpexCategorySum, error)
		// ListChangedShipmentsForActualCost returns shipments whose actual carrier cost changed after
		// afterTS (the shipping_actual checkpoint), for the wave-3 6030 pull (3.1). The worker reposts each.
		ListChangedShipmentsForActualCost(ctx context.Context, afterTS, startDate time.Time) ([]entity.AcctShipmentCostFacts, error)
		// ListDevExpensesForPosting returns tech_card_dev_expense rows created on/after startDate, for the
		// wave-3 6210 dev-expense pull (3.2) — a full reconcile scan (the table has no updated_at).
		ListDevExpensesForPosting(ctx context.Context, startDate time.Time) ([]entity.AcctDevExpenseFacts, error)

		// --- wave 4: Revolut bank inbox (4.1) ---
		// ImportBankTxns deduplicates parsed inbox lines into acct_bank_txn (external_id UNIQUE), applies
		// the acct_bank_rule substring suggestions, and reports parsed/imported/skipped counts.
		ImportBankTxns(ctx context.Context, txns []entity.AcctBankTxnInsert) (entity.AcctBankImportResult, error)
		// ListBankTxns returns inbox lines filtered by state ("" = all), newest first, bounded to limit.
		ListBankTxns(ctx context.Context, state string, limit int) ([]entity.AcctBankTxn, error)
		// GetBankTxn loads one inbox line (sql.ErrNoRows when absent).
		GetBankTxn(ctx context.Context, id int) (*entity.AcctBankTxn, error)
		// SetBankTxnPosted marks a line posted and links it to its journal entry (no-op if already posted).
		SetBankTxnPosted(ctx context.Context, id, entryID int) error
		// SetBankTxnIgnored marks a not-yet-posted line ignored and persists the operator's reason
		// (an ignored line books nothing, so the reason is its only trace).
		SetBankTxnIgnored(ctx context.Context, id int, reason string) error
		// ListBankRules returns the substring→account suggestion rules.
		ListBankRules(ctx context.Context) ([]entity.AcctBankRule, error)
		// CreateBankRule inserts a suggestion rule and returns its id.
		CreateBankRule(ctx context.Context, pattern, accountCode string) (int, error)
		// DeleteBankRule removes a suggestion rule (sql.ErrNoRows when absent).
		DeleteBankRule(ctx context.Context, id int) error

		// --- wave 4: Stripe disputes (4.3) ---
		// GetEntryBySource returns the journal-entry header for a (source_type, source_key), sql.ErrNoRows
		// when none — the dispute worker uses it to find the open dispute entry to reverse on a win.
		GetEntryBySource(ctx context.Context, sourceType entity.AcctSourceType, sourceKey string) (*entity.AcctJournalEntry, error)

		// --- wave 4: AP/AR subledgers (4.4) ---
		// CreateSupplier inserts a supplier (unique name) and returns its id.
		CreateSupplier(ctx context.Context, in entity.SupplierInsert) (int, error)
		// ListSuppliers returns the supplier catalog, name-ordered.
		ListSuppliers(ctx context.Context) ([]entity.Supplier, error)
		// GetPayables returns the open Accounts-Payable (2010) position per supplier (accrued − paid).
		GetPayables(ctx context.Context) ([]entity.AcctPayableRow, error)
		// GetReceivables returns the open Accounts-Receivable (1040) position per bank-invoice order.
		GetReceivables(ctx context.Context) ([]entity.AcctReceivableRow, error)
	}

	// BQClient is the BigQuery analytics client interface. Implementations can be mocked for testing.
	BQClient interface {
		CircuitBreakerState() circuitbreaker.State
		Close() error
		GetFunnelAnalysis(ctx context.Context, startDate, endDate time.Time) ([]entity.DailyFunnel, error)
		GetFunnelAnalysisStream(ctx context.Context, startDate, endDate time.Time, batchSize int, fn func([]entity.DailyFunnel) error) error
		GetOOSImpact(ctx context.Context, startDate, endDate time.Time) ([]entity.OOSImpactMetric, error)
		GetPaymentFailures(ctx context.Context, startDate, endDate time.Time) ([]entity.PaymentFailureMetric, error)
		GetWebVitals(ctx context.Context, startDate, endDate time.Time) ([]entity.WebVitalMetric, error)
		GetUserJourneys(ctx context.Context, startDate, endDate time.Time, limit int) ([]entity.UserJourneyMetric, error)
		GetSessionDuration(ctx context.Context, startDate, endDate time.Time) ([]entity.SessionDurationMetric, error)
		GetSizeIntent(ctx context.Context, startDate, endDate time.Time) ([]bq.SizeIntentRow, error)
		GetDeviceFunnel(ctx context.Context, startDate, endDate time.Time) ([]entity.DeviceFunnelMetric, error)
		GetProductEngagement(ctx context.Context, startDate, endDate time.Time) ([]entity.ProductEngagementMetric, error)
		GetFormErrors(ctx context.Context, startDate, endDate time.Time) ([]entity.FormErrorMetric, error)
		GetExceptions(ctx context.Context, startDate, endDate time.Time) ([]entity.ExceptionMetric, error)
		Get404Pages(ctx context.Context, startDate, endDate time.Time) ([]entity.NotFoundMetric, error)
		GetHeroFunnel(ctx context.Context, startDate, endDate time.Time) ([]entity.HeroFunnelMetric, error)
		GetSizeConfidence(ctx context.Context, startDate, endDate time.Time) ([]entity.SizeConfidenceMetric, error)
		GetPaymentRecovery(ctx context.Context, startDate, endDate time.Time) ([]entity.PaymentRecoveryMetric, error)
		GetCheckoutTimings(ctx context.Context, startDate, endDate time.Time) ([]entity.CheckoutTimingMetric, error)
		GetAddToCartRate(ctx context.Context, startDate, endDate time.Time) ([]entity.AddToCartRateRow, error)
		GetBrowserBreakdown(ctx context.Context, startDate, endDate time.Time) ([]entity.BrowserBreakdownRow, error)
		GetNewsletterSignups(ctx context.Context, startDate, endDate time.Time) ([]entity.NewsletterMetricRow, error)
		GetAbandonedCart(ctx context.Context, startDate, endDate time.Time) ([]entity.AbandonedCartRow, error)
		GetCampaignAttribution(ctx context.Context, startDate, endDate time.Time) ([]entity.CampaignAttributionRow, error)
		// GetOrderChannelMap maps each GA4 client_id to its last non-direct UTM channel, for
		// server-side settled-revenue attribution (task 20 step 2).
		GetOrderChannelMap(ctx context.Context, startDate, endDate time.Time) ([]entity.OrderChannelRow, error)
		GetTimeOnPage(ctx context.Context, startDate, endDate time.Time) ([]entity.TimeOnPageRow, error)
		GetProductZoom(ctx context.Context, startDate, endDate time.Time) ([]entity.ProductZoomRow, error)
		GetImageSwipes(ctx context.Context, startDate, endDate time.Time) ([]entity.ImageSwipeRow, error)
		GetSizeGuideClicks(ctx context.Context, startDate, endDate time.Time) ([]entity.SizeGuideClickRow, error)
		GetDetailsExpansion(ctx context.Context, startDate, endDate time.Time) ([]entity.DetailsExpansionRow, error)
		GetNotifyMeIntent(ctx context.Context, startDate, endDate time.Time) ([]entity.NotifyMeIntentRow, error)
	}

	// GA4DataStore handles GA4 Data API persistence (raw GA4 metrics)
	GA4DataStore interface {
		SaveGA4DailyMetrics(ctx context.Context, metrics []ga4.DailyMetrics) error
		SaveGA4ProductPageMetrics(ctx context.Context, metrics []ga4.ProductPageMetrics) error
		SaveGA4CountryMetrics(ctx context.Context, metrics []ga4.CountryMetrics) error
		SaveGA4EcommerceMetrics(ctx context.Context, metrics []ga4.EcommerceMetrics) error
		SaveGA4ProductConversion(ctx context.Context, metrics []ga4.ProductConversionMetrics) error
		GetGA4DailyMetrics(ctx context.Context, from, to time.Time) ([]ga4.DailyMetrics, error)
		GetGA4ProductPageMetrics(ctx context.Context, from, to time.Time, limit int) ([]entity.ProductViewMetric, error)
		GetGA4SessionsByCountry(ctx context.Context, from, to time.Time, limit int) ([]entity.GeographySessionMetric, error)
	}

	// BQCacheStoreRead handles BigQuery precomputed analytics cache reads.
	// High-cardinality methods accept limit, offset for pagination; 0 limit uses default 500.
	BQCacheStoreRead interface {
		SumBQFunnelAnalysis(ctx context.Context, from, to time.Time) (*entity.FunnelAggregate, error)
		GetDailyBQFunnelAnalysis(ctx context.Context, from, to time.Time) ([]entity.DailyFunnel, error)
		GetBQOOSImpact(ctx context.Context, from, to time.Time, limit, offset int) ([]entity.OOSImpactMetric, error)
		GetBQPaymentFailures(ctx context.Context, from, to time.Time) ([]entity.PaymentFailureMetric, error)
		GetBQWebVitals(ctx context.Context, from, to time.Time) ([]entity.WebVitalMetric, error)
		GetBQUserJourneys(ctx context.Context, from, to time.Time, limit, offset int) ([]entity.UserJourneyMetric, error)
		GetBQSessionDuration(ctx context.Context, from, to time.Time) ([]entity.SessionDurationMetric, error)
		GetBQSizeIntent(ctx context.Context, from, to time.Time, limit, offset int) ([]bq.SizeIntentRow, error)
		GetBQDeviceFunnel(ctx context.Context, from, to time.Time) ([]entity.DeviceFunnelMetric, error)
		GetBQProductEngagement(ctx context.Context, from, to time.Time, limit, offset int) ([]entity.ProductEngagementMetric, error)
		GetBQFormErrors(ctx context.Context, from, to time.Time, limit, offset int) ([]entity.FormErrorMetric, error)
		GetBQExceptions(ctx context.Context, from, to time.Time, limit, offset int) ([]entity.ExceptionMetric, error)
		GetBQNotFoundPages(ctx context.Context, from, to time.Time, limit, offset int) ([]entity.NotFoundMetric, error)
		GetBQHeroFunnel(ctx context.Context, from, to time.Time) ([]entity.HeroFunnelMetric, error)
		SumBQHeroFunnel(ctx context.Context, from, to time.Time) (*entity.HeroFunnelAggregate, error)
		GetBQSizeConfidence(ctx context.Context, from, to time.Time, limit, offset int) ([]entity.SizeConfidenceMetric, error)
		GetBQPaymentRecovery(ctx context.Context, from, to time.Time) ([]entity.PaymentRecoveryMetric, error)
		GetBQCheckoutTimings(ctx context.Context, from, to time.Time) ([]entity.CheckoutTimingMetric, error)
		GetBQAddToCartRate(ctx context.Context, from, to time.Time, granularity entity.TrendGranularity, limit, offset int) (*entity.AddToCartRateAnalysis, error)
		GetBQBrowserBreakdown(ctx context.Context, from, to time.Time, limit, offset int) ([]entity.BrowserBreakdownRow, error)
		GetBQNewsletter(ctx context.Context, from, to time.Time) ([]entity.NewsletterMetricRow, error)
		GetBQAbandonedCart(ctx context.Context, from, to time.Time) ([]entity.AbandonedCartRow, error)
		GetBQCampaignAttribution(ctx context.Context, from, to time.Time, limit, offset int) ([]entity.CampaignAttributionRow, error)
		GetBQCampaignAttributionBySourceMedium(ctx context.Context, from, to time.Time) ([]entity.CampaignAttributionAggregated, error)
		GetBQCampaignAttributionAggregated(ctx context.Context, from, to time.Time, limit, offset int) ([]entity.CampaignAttributionAggregatedFull, error)
		GetBQTimeOnPage(ctx context.Context, from, to time.Time, limit, offset int) ([]entity.TimeOnPageRow, error)
		GetBQProductZoom(ctx context.Context, from, to time.Time, limit, offset int) ([]entity.ProductZoomRow, error)
		GetBQImageSwipes(ctx context.Context, from, to time.Time, limit, offset int) ([]entity.ImageSwipeRow, error)
		GetBQSizeGuideClicks(ctx context.Context, from, to time.Time, limit, offset int) ([]entity.SizeGuideClickRow, error)
		GetBQDetailsExpansion(ctx context.Context, from, to time.Time, limit, offset int) ([]entity.DetailsExpansionRow, error)
		GetBQNotifyMeIntent(ctx context.Context, from, to time.Time, limit, offset int) ([]entity.NotifyMeIntentRow, error)
		// GetChannelSpendByCampaign returns operator-entered marketing spend aggregated by
		// channel over [from, to] in base currency, for computing ROAS.
		GetChannelSpendByCampaign(ctx context.Context, from, to time.Time) ([]entity.ChannelSpendRow, error)
	}

	// BQCacheStoreWriter handles BigQuery precomputed analytics cache writes
	BQCacheStoreWriter interface {
		// UpsertChannelSpend records operator-entered marketing spend per channel per day.
		UpsertChannelSpend(ctx context.Context, rows []entity.ChannelSpendInsert) error
		DeleteBQFunnelAnalysisByDateRange(ctx context.Context, startDate, endDate time.Time) error
		InsertBQFunnelAnalysisBatch(ctx context.Context, rows []entity.DailyFunnel) error
		SaveBQFunnelAnalysis(ctx context.Context, rows []entity.DailyFunnel) error
		SaveBQOOSImpact(ctx context.Context, rows []entity.OOSImpactMetric) error
		SaveBQPaymentFailures(ctx context.Context, rows []entity.PaymentFailureMetric) error
		SaveBQWebVitals(ctx context.Context, rows []entity.WebVitalMetric) error
		SaveBQUserJourneys(ctx context.Context, rows []entity.UserJourneyMetric) error
		SaveBQSessionDuration(ctx context.Context, rows []entity.SessionDurationMetric) error
		SaveBQSizeIntent(ctx context.Context, rows []bq.SizeIntentRow) error
		SaveBQDeviceFunnel(ctx context.Context, rows []entity.DeviceFunnelMetric) error
		SaveBQProductEngagement(ctx context.Context, rows []entity.ProductEngagementMetric) error
		SaveBQFormErrors(ctx context.Context, rows []entity.FormErrorMetric) error
		SaveBQExceptions(ctx context.Context, rows []entity.ExceptionMetric) error
		SaveBQNotFoundPages(ctx context.Context, rows []entity.NotFoundMetric) error
		SaveBQHeroFunnel(ctx context.Context, rows []entity.HeroFunnelMetric) error
		SaveBQSizeConfidence(ctx context.Context, rows []entity.SizeConfidenceMetric) error
		SaveBQPaymentRecovery(ctx context.Context, rows []entity.PaymentRecoveryMetric) error
		SaveBQCheckoutTimings(ctx context.Context, rows []entity.CheckoutTimingMetric) error
		SaveBQAddToCartRate(ctx context.Context, rows []entity.AddToCartRateRow) error
		SaveBQBrowserBreakdown(ctx context.Context, rows []entity.BrowserBreakdownRow) error
		SaveBQNewsletter(ctx context.Context, rows []entity.NewsletterMetricRow) error
		SaveBQAbandonedCart(ctx context.Context, rows []entity.AbandonedCartRow) error
		SaveBQCampaignAttribution(ctx context.Context, rows []entity.CampaignAttributionRow) error
		// SaveBQOrderChannel upserts the client_id→channel attribution map (task 20 step 2), keyed on
		// client_id so a client's latest non-direct touch replaces the prior one.
		SaveBQOrderChannel(ctx context.Context, rows []entity.OrderChannelRow) error
		SaveBQTimeOnPage(ctx context.Context, rows []entity.TimeOnPageRow) error
		SaveBQProductZoom(ctx context.Context, rows []entity.ProductZoomRow) error
		SaveBQImageSwipes(ctx context.Context, rows []entity.ImageSwipeRow) error
		SaveBQSizeGuideClicks(ctx context.Context, rows []entity.SizeGuideClickRow) error
		SaveBQDetailsExpansion(ctx context.Context, rows []entity.DetailsExpansionRow) error
		SaveBQNotifyMeIntent(ctx context.Context, rows []entity.NotifyMeIntentRow) error
	}

	// BQCacheStore combines read and write for backward compatibility
	BQCacheStore interface {
		BQCacheStoreRead
		BQCacheStoreWriter
	}

	// SyncStatusStore handles sync metadata and retention
	SyncStatusStore interface {
		UpdateGA4SyncStatus(ctx context.Context, syncType string, lastSyncDate time.Time, success bool, recordsSynced int, errorMsg string) error
		GetGA4LastSyncDate(ctx context.Context, syncType string) (time.Time, error)
		GetGA4MinLastSyncDate(ctx context.Context) (time.Time, error)
		GetAllSyncStatuses(ctx context.Context) ([]entity.SyncSourceStatus, error)
		// InvalidateBQAnalyticsSyncStatus sets success=false for all sync_type values prefixed with bq_
		// so metrics freshness treats BQ cache as stale until the next successful worker run.
		InvalidateBQAnalyticsSyncStatus(ctx context.Context, reason string) (rowsAffected int64, err error)
		DeleteOldAnalyticsData(ctx context.Context, olderThan time.Time) (int64, error)
	}

	Language interface {
		GetAllLanguages(ctx context.Context) ([]entity.Language, error)
		GetActiveLanguages(ctx context.Context) ([]entity.Language, error)
		GetLanguageByCode(ctx context.Context, code string) (*entity.Language, error)
		GetDefaultLanguage(ctx context.Context) (*entity.Language, error)
	}
	Media interface {
		AddMedia(ctx context.Context, media *entity.MediaItem) (int, error)
		GetMediaById(ctx context.Context, id int) (*entity.MediaFull, error)
		GetMediaByIds(ctx context.Context, ids []int) (map[int]entity.MediaFull, error)
		DeleteMediaById(ctx context.Context, id int) error
		// ReplaceMediaPicture writes a new picture (urls, sizes, blurhash, pixel preview, content
		// hash) into row id in place; id, created_at and every lib_* column stay. A row twinned to
		// a library file by its old content hash keeps that twin (lib_source_sha256 pins it). No
		// row = entity.ErrMediaNotFound.
		ReplaceMediaPicture(ctx context.Context, id int, media *entity.MediaItem) error
		ListMediaPaged(ctx context.Context, limit, offset int, orderFactor entity.OrderFactor) ([]entity.MediaFull, error)
		ListMediaMonths(ctx context.Context) ([]entity.MonthCount, error)
		// ListMediaFacets counts the entire media library by client-visible content type,
		// thumbnail dimensions, and whether GetMediaUsage would return at least one ref.
		ListMediaFacets(ctx context.Context) ([]entity.MediaFacetRow, int, error)
		// GetMediaUsage reports which entities still reference each of the given media ids,
		// so the library can tell a free file from one standing on the storefront. Ids with
		// no references are absent from the map. One query covers the whole batch.
		GetMediaUsage(ctx context.Context, ids []int) (map[int][]entity.MediaUsageRef, error)
		// FindMediaByContentHash looks a media item up by the hex SHA-256 of its full-size
		// object, so an import can reuse a file that is already stored instead of uploading
		// a second copy of identical bytes. Returns (nil, nil) when nothing matches —
		// including for an empty hash and for every row written before migration 0336,
		// which carry NULL and are meant to match nothing.
		FindMediaByContentHash(ctx context.Context, hash string) (*entity.MediaFull, error)
		// DeleteMediaByIdIfUnused deletes the row only when nothing in the database references
		// it, taking that decision and the delete under one lock. It returns whether the row
		// went and, when it did not, the references that kept it.
		//
		// It exists because DeleteMediaById is not safe for a caller compensating a failed
		// import: content-hash de-duplication means the row it minted may already have been
		// ADOPTED by another import that committed first, and the several ON DELETE SET NULL
		// foreign keys into media(id) let that delete succeed and blank the winner's picture
		// instead of refusing. "Still used" is not an error — it means the row is no longer
		// the caller's to take back, and neither are the objects behind it.
		DeleteMediaByIdIfUnused(ctx context.Context, id int) (deleted bool, refs []entity.MediaUsageRef, err error)
		// SetMediaLibraryMeta records upload metadata for the library list (file name, size,
		// uploader, source sha). COALESCE on every column: it never overwrites, so a dedup hit
		// keeps the first uploader's values. Kind and folder are not written here.
		SetMediaLibraryMeta(ctx context.Context, id int, m entity.MediaLibraryMeta) error
		// ListMediaMissingPixelPreview pages (by id, after afterID) through raster rows that have
		// no pixel_preview yet — the backfill's work list. Video, SVG and GLB thumbnails are skipped.
		ListMediaMissingPixelPreview(ctx context.Context, afterID, limit int) ([]entity.MediaPixelPreviewCandidate, error)
		// SetMediaPixelPreview fills pixel_preview only while it is still NULL (idempotent, never
		// overwrites an upload-time value). Reports whether the row was written.
		SetMediaPixelPreview(ctx context.Context, id int, preview string) (bool, error)
	}

	// TechCardFiles files a tech card's media and library files into the library tree
	// library / <collection> / <item> / {dxf, moodboard, prototyping, fittings / <date>, other} (0492).
	// Only rows that are out of every folder and were never filed before move; a row a person moved
	// stays where they put it.
	TechCardFiles interface {
		// File files one card; idempotent. A missing or backend-owned system card is a no-op.
		File(ctx context.Context, techCardID int) error
		// FileRelated files every card ref points at (a fitting's, a sample's, a task's…), each in
		// its own transaction.
		FileRelated(ctx context.Context, ref entity.TechCardFilingRef) error
		// FileAll files every card. A dry run writes nothing and reports what a real run would do.
		FileAll(ctx context.Context, dryRun bool) (entity.TechCardFilingReport, error)
	}

	// Library is the unified library: media rows and library files as one list keyed by
	// (source, id), plus the shared folder tree. The files branch always applies the
	// caller's file visibility; b says which branches the caller may read at all.
	Library interface {
		CreateFolder(ctx context.Context, parentID int, name string, createdByID int) (*entity.LibraryFolder, error)
		RenameFolder(ctx context.Context, id int, name string) (*entity.LibraryFolder, error)
		MoveFolder(ctx context.Context, id, newParentID int) (*entity.LibraryFolder, error)
		SetFolderLabels(ctx context.Context, id int, color string, topicIDs []int) (*entity.LibraryFolder, error)
		// LabelItems applies colour and topic deltas to files, photos (media) and folders in one
		// transaction, all or nothing, and answers the ids NewTopics resolved to (same order). A
		// missing or hidden file is entity.ErrLibraryLabelFileNotFound, a missing photo
		// entity.ErrLibraryLabelMediaNotFound, a missing folder entity.ErrFolderNotFound, a missing
		// topic entity.ErrFolderTopicNotFound, a bad colour word entity.ErrFolderColorInvalid.
		LabelItems(ctx context.Context, c entity.LibraryLabelChange) ([]int, error)
		// MediaTopics returns the topics on each photo (library_media_topic), ordered by name; a
		// photo without topics is absent.
		MediaTopics(ctx context.Context, ids []int) (map[int][]entity.FileTopic, error)
		// TouchTopics marks tags as just used (picked as a filter): they move to the top of the tag
		// lists. Unknown ids are a no-op.
		TouchTopics(ctx context.Context, ids []int) error
		// DeleteFolder deletes the folder and releases its contents: items go unfiled, subfolders
		// move up to its parent (entity.ErrFolderNameTaken on a sibling name clash).
		DeleteFolder(ctx context.Context, id int) error
		// MoveItems is all or nothing; folderID 0 takes the items out of every folder.
		MoveItems(ctx context.Context, refs []entity.LibraryRef, folderID int) (int, error)
		// FindMediaBySourceSha returns (nil, nil) when no media row matches.
		FindMediaBySourceSha(ctx context.Context, sha256 string) (*entity.MediaFull, error)
		// MediaTwinIDs is FindMediaBySourceSha for many shas at once: lowercased sha -> the lowest
		// matching media id; blank shas and shas without a twin are absent.
		MediaTwinIDs(ctx context.Context, sha256s []string) (map[string]int, error)
		SetMediaFolder(ctx context.Context, mediaID, folderID int) error
		ListItems(ctx context.Context, b entity.LibraryBranches, f entity.LibraryItemFilter, sort entity.LibrarySort, limit, offset int) ([]entity.LibraryItemRow, int, error)
		Facets(ctx context.Context, b entity.LibraryBranches, f entity.LibraryItemFilter) (*entity.LibraryFacets, error)
		FileUsedIDs(ctx context.Context, ids []int) (map[int]bool, error)
		ListFolders(ctx context.Context, b entity.LibraryBranches, f entity.LibraryItemFilter) ([]entity.LibraryFolder, error)
		GetFolderZip(ctx context.Context, id int, access entity.LibraryFolderZipAccess) (*entity.LibraryFolderZip, error)
		// Folder share link (0495): level team | link, epoch model of the file link.
		// GetFolder reads one folder (entity.ErrFolderNotFound when missing).
		GetFolder(ctx context.Context, id int) (*entity.LibraryFolder, error)
		GetFolderAccess(ctx context.Context, folderID int) (*entity.LibraryFolderAccess, error)
		SetFolderAccess(ctx context.Context, folderID int, level entity.LibraryFolderAccessLevel, ttlHours int, actor string) (*entity.LibraryFolderAccess, error)
		RotateFolderLink(ctx context.Context, folderID int) (*entity.LibraryFolderPublicAccess, error)
		ListSharedFolders(ctx context.Context) ([]entity.SharedLibraryFolder, error)
		// The public route's reads: sql.ErrNoRows when the folder / item is not reachable by the link.
		GetFolderByPublicLink(ctx context.Context, folderID int) (*entity.LibraryFolderLinkTarget, error)
		ListFolderPublicItems(ctx context.Context, folderID int) ([]entity.LibraryFolderPublicItem, error)
		GetFolderPublicZip(ctx context.Context, folderID int) (*entity.LibraryFolderZip, error)
		GetFolderPublicFile(ctx context.Context, folderID, fileID int) (*entity.LibraryFileLinkTarget, error)
		GetFolderPublicMedia(ctx context.Context, folderID, mediaID int) (*entity.LibraryFolderPublicMedia, error)
		RecordFolderPublicAccess(ctx context.Context, counts map[int]int64, last map[int]time.Time) error
	}

	Admin interface {
		// AddAccount creates an account with an initial permission set; isSuper
		// grants full access (permissions are then ignored).
		AddAccount(ctx context.Context, username, pwHash string, isSuper bool, perms []entity.AdminPermission) error
		// SetAccountPermissions replaces an account's super flag and permission set.
		SetAccountPermissions(ctx context.Context, username string, isSuper bool, perms []entity.AdminPermission) error
		// SetAccountDisabled toggles whether an account may authenticate or use existing tokens.
		SetAccountDisabled(ctx context.Context, username string, disabled bool) error
		// SetAccountRole writes a team member's role (the super flag) under the row's lock: a promotion
		// keeps the per-section rows behind the flag, a step down gives them back, or writes fallback
		// when there are none; disabled and join_pending stay. false = no such account.
		SetAccountRole(ctx context.Context, username string, isSuper bool, fallback []entity.AdminPermission) (bool, error)
		DeleteAdmin(ctx context.Context, username string) error
		ChangePassword(ctx context.Context, un, newHash string) error
		PasswordHashByUsername(ctx context.Context, un string) (string, error)
		GetAdminByUsername(ctx context.Context, username string) (*entity.Admin, error)
		// GetAccountWithPermissions returns an account with its resolved permissions.
		GetAccountWithPermissions(ctx context.Context, username string) (*entity.AdminAccount, error)
		// ListAccounts returns every account with its permissions and specialties.
		ListAccounts(ctx context.Context) ([]entity.AdminAccount, error)
		// CountSuperAdmins returns the number of enabled super-admin accounts.
		CountSuperAdmins(ctx context.Context) (int, error)
		// ListAdminRefs is the people picker's narrow read: id, username, is_super
		// and specialties of the accounts that can still be assigned anything
		// (disabled ones are excluded). Deliberately not a projection of
		// ListAccounts — it must never load permissions or password hashes, because
		// any authenticated account may reach it.
		ListAdminRefs(ctx context.Context) ([]entity.AdminRef, error)
		// ListSpecialties returns the whole self-description vocabulary, most used
		// first. A specialty grants nothing; it is what makes a people picker
		// searchable by what somebody does.
		ListSpecialties(ctx context.Context) ([]string, error)
		// SetSpecialties REPLACES one account's specialties. Names in
		// newSpecialties are created on the fly into the shared vocabulary, exactly
		// as topics are on a file. specialtyIDs must be deduped by the caller — a
		// repeat reaches the unique key as a raw 1062. Returns
		// entity.ErrAdminSpecialtyVocabularyFull when the new names would push the
		// shared dictionary past its cap.
		SetSpecialties(ctx context.Context, adminID int, specialtyIDs []int, newSpecialties []string) error
		// DeleteSpecialty removes ONE entry from the shared vocabulary, BY NAME — по имени, потому
		// что имя это и есть ключ словаря снаружи: наружу (ListAdmins) едут строки, id клиенту не
		// показывают вовсе, а уникальность имени регистро-независима на уровне таблицы.
		//
		// ЗАЧЕМ УДАЛЕНИЕ ВООБЩЕ ЕСТЬ. Пополнять словарь может любой аутентифицированный (Р1) —
		// значит, первая же опечатка вечна и видна на КАЖДОМ экране с пикером людей. Справочник,
		// который умеет только расти, чинится походом в прод-базу; чинить опечатку так нельзя.
		//
		// Отказывает на непустых связях (entity.ErrAdminSpecialtyInUse с числом аккаунтов) — FK
		// стоит RESTRICT ровно для этого, и удаление «заодно со связями» сняло бы специальность с
		// живых людей молча. sql.ErrNoRows, когда такой позиции нет.
		DeleteSpecialty(ctx context.Context, name string) error
	}

	Settings interface {
		AddShipmentCarrier(ctx context.Context, carrier *entity.ShipmentCarrierInsert, prices map[string]decimal.Decimal, allowedRegions []string) (int, error)
		UpdateShipmentCarrier(ctx context.Context, id int, carrier *entity.ShipmentCarrierInsert, prices map[string]decimal.Decimal, allowedRegions []string) error
		DeleteShipmentCarrier(ctx context.Context, id int) error
		SetShipmentCarrierAllowance(ctx context.Context, carrier string, allowance bool) error
		SetShipmentCarrierPrices(ctx context.Context, carrier string, prices map[string]decimal.Decimal) error
		SetPaymentMethodAllowance(ctx context.Context, paymentMethod entity.PaymentMethodName, allowance bool) error
		// SetPaymentMethodFees sets a method's estimated processing-fee model (percent + fixed).
		SetPaymentMethodFees(ctx context.Context, paymentMethod entity.PaymentMethodName, feePct, feeFixed decimal.Decimal) error
		SetPaymentIsProd(ctx context.Context, isProd bool) error
		SetSiteAvailability(ctx context.Context, allowance bool) error
		SetMaxOrderItems(ctx context.Context, count int) error
		SetBigMenu(ctx context.Context, bigMenu bool) error
		SetAnnounce(ctx context.Context, link string, translations []entity.AnnounceTranslation) error
		GetAnnounce(ctx context.Context) (*entity.AnnounceWithTranslations, error)
		SetOrderExpirationSeconds(ctx context.Context, seconds int) error
		SetComplimentaryShippingPrices(ctx context.Context, prices map[string]decimal.Decimal) error
		GetComplimentaryShippingPrices(ctx context.Context) (map[string]decimal.Decimal, error)
		GetBackgroundHeroColor(ctx context.Context) (string, error)
		SetBackgroundHeroColor(ctx context.Context, color string) error
	}

	// Workshop is «дом настроек цеха» (Ф2.5, 0272): the singleton row of shop-floor constants that
	// several phases of the cutting plan each assumed existed. Distinct from Settings, which is the
	// STOREFRONT's configuration (carriers, payment, site availability) — nothing about the workshop
	// belongs on that surface and nothing here belongs on the storefront.
	Workshop interface {
		GetSettings(ctx context.Context) (*entity.WorkshopSettings, error)
		// UpdateSettings applies a partial patch (a setting the patch does not name keeps its stored
		// value) and returns the resulting configuration.
		UpdateSettings(ctx context.Context, patch entity.WorkshopSettingsPatch, updatedBy string) (*entity.WorkshopSettings, error)
	}

	// AI is the AI providers store (0373 config, 0374 ledger): which provider is on and with which
	// (encrypted) key, which provider answers which purpose, and one ledger row per physical call.
	//
	// Every config write bumps ai_settings.config_version in the SAME transaction; the registry polls
	// ConfigVersion and reloads GetConfig when it moved. A write that names expectedVersion fails with
	// entity.ErrAIVersionConflict when somebody else saved first. SetProviderKey and UpsertModel bump
	// WITHOUT the check, so a caller that also makes a checked write in the same request must make
	// the checked one first.
	AI interface {
		GetConfig(ctx context.Context) (*entity.AIConfig, error)
		ConfigVersion(ctx context.Context) (uint64, error)
		// UpdateProvider bumps config_version in the same tx; ErrAIVersionConflict on mismatch.
		UpdateProvider(ctx context.Context, key string, patch entity.AIProviderPatch, expectedVersion uint64, by string) error
		// SetProviderKey stores ciphertext; enc == nil (or empty) clears the slot. Bumps the version
		// without a check: a key write must never be blocked by a stale page.
		SetProviderKey(ctx context.Context, key string, kind entity.AIKeyKind, enc []byte, last4 string, by string) error
		SetDefaults(ctx context.Context, patch entity.AIDefaultsPatch, expectedVersion uint64, by string) error
		// SetRoute replaces the purpose's whole route inside one tx (DELETE purpose; INSERT positions
		// 1..n in candidate order) and, in that same tx, records every slug the route names in ai_model
		// (a "" provider resolved from the tx's own settings read; an existing row left as it is).
		SetRoute(ctx context.Context, purpose string, candidates []entity.AIRouteCandidate, expectedVersion uint64, by string) error
		// UpsertModel writes one ai_model row (no UI CRUD); bumps without a check. Route slugs are
		// recorded by SetRoute, not here.
		UpsertModel(ctx context.Context, m entity.AIModel, by string) error
		// RecentFaults is the panel's provider badge: per provider, the most frequent configuration
		// fault (key_rejected | out_of_credits | model_unknown) among its failed|free ledger rows since
		// `since` — a key fault only when it is newer than the provider's last api-key write. A provider
		// with none is absent.
		RecentFaults(ctx context.Context, since time.Time) (map[string]string, error)

		// BeginCall inserts a ledger row with status 'dispatching' and returns its id.
		BeginCall(ctx context.Context, start entity.AICallStart) (int64, error)
		// FinishCall finalises a 'dispatching' row; an already-finished row is left alone (nil).
		FinishCall(ctx context.Context, id int64, end entity.AICallEnd) error
		// PriceAcceptedCall finalises the 'accepted' row of (run, attempt, call); otherwise nil.
		PriceAcceptedCall(ctx context.Context, runID, attemptNo, callNo int, end entity.AICallEnd) error
		// SweepDispatching turns 'dispatching' rows that occurred before olderThan into 'unknown'
		// (error_code 'sweeper') and returns how many.
		SweepDispatching(ctx context.Context, olderThan time.Time) (int64, error)
		// SpendReport sums the ledger over day_local BETWEEN fromDay AND toDay (inclusive, YYYY-MM-DD).
		SpendReport(ctx context.Context, fromDay, toDay string) (*entity.AISpendReport, error)
		// SpendSince sums known costs plus the conservative liability of unpriced non-free rows with
		// day_local >= fromDay (YYYY-MM-DD): the month the team cap gate compares against.
		SpendSince(ctx context.Context, fromDay string) (decimal.Decimal, error)
		// UpsertCostDaily writes the providers' own daily numbers (reconciliation).
		UpsertCostDaily(ctx context.Context, rows []entity.AICostDaily) error
		// GetUsageSnapshot reads the base a cumulative provider's day is measured from (0380);
		// nil, nil when the provider has none yet.
		GetUsageSnapshot(ctx context.Context, provider string) (*entity.AIUsageSnapshot, error)
		// PutUsageSnapshot replaces the provider's base (one row per provider).
		PutUsageSnapshot(ctx context.Context, s entity.AIUsageSnapshot) error
	}

	// PatternObjects manages pattern_object_access rows — per-object revocation epoch,
	// expiry policy and coarse access stats behind the tokenized pattern read path
	// /api/p/{token}. Rows are created lazily; a missing row means default access state.
	PatternObjects interface {
		GetById(ctx context.Context, id int64) (*entity.PatternObjectAccess, error)
		// EnsureByKeys returns rows for the given objects (key + source host), creating missing
		// ones (epoch 0, no expiry) without touching existing state.
		EnsureByKeys(ctx context.Context, refs []entity.PatternObjectRef) (map[entity.PatternObjectID]entity.PatternObjectAccess, error)
		// BumpEpoch invalidates every token minted for the object so far.
		BumpEpoch(ctx context.Context, id int64) error
		// Revoke hard-disables access until un-revoked (distinct from a rotating bump).
		Revoke(ctx context.Context, id int64, at time.Time) error
		// RecordAccess folds a debounced batch of access stats into the rows.
		RecordAccess(ctx context.Context, counts map[int64]int64, last map[int64]time.Time) error
		// DeleteByKeys drops the rows of objects that were garbage-collected, matched by key AND
		// source host: the same key on another host is another object whose row stays.
		DeleteByKeys(ctx context.Context, ids []entity.PatternObjectID) error

		// Card-viewer rows (tech_card_pattern_viewer_access, 0288): the card-level twin of
		// the object rows above, behind /api/pv/{token}. Keyed by TECH CARD id — a 'c'
		// token must resolve through these, never through GetById (the id spaces overlap
		// numerically and name different things).
		//
		// EnsureCardViewer returns the card's row, creating it lazily (epoch 1, no expiry)
		// without touching existing state. GetCardViewer returns sql.ErrNoRows when absent.
		EnsureCardViewer(ctx context.Context, techCardID int) (*entity.TechCardPatternViewerAccess, error)
		GetCardViewer(ctx context.Context, techCardID int) (*entity.TechCardPatternViewerAccess, error)
		// RecordCardViewerAccess folds a debounced batch of viewer access stats into the rows.
		RecordCardViewerAccess(ctx context.Context, counts map[int]int64, last map[int]time.Time) error
	}

	Waitlist interface {
		AddToWaitlist(ctx context.Context, productId int, sizeId int, email string) error
		GetWaitlistEntriesByProductSize(ctx context.Context, productId int, sizeId int) ([]entity.WaitlistEntry, error)
		RemoveFromWaitlist(ctx context.Context, productId int, sizeId int, email string) error
		RemoveFromWaitlistBatch(ctx context.Context, productId int, sizeId int) error
		GetWaitlistEntriesWithBuyerNames(ctx context.Context, productId int, sizeId int) ([]entity.WaitlistEntryWithBuyer, error)
	}
	// Design is the DESIGN band store: generation runs and their paid attempts, the pictures they
	// produce, the bench that promotes a picture into a view, the frozen sheet versions that get
	// printed, the vector edit layers and the day's money.
	//
	// ⚠ THIS INTERFACE IS FROZEN WHOLE, INCLUDING THE METHODS WHOSE BODIES ARRIVE IN THE NEXT
	// WAVE. It and its registration in internal/store/store.go are the SEAM between the two
	// waves; an interface that shipped only the implemented half would force the next executor to
	// reopen exactly these two files — the two files every other agent working in this tree also
	// has a reason to touch. The generative methods therefore exist here now and refuse with
	// entity.ErrDesignNotImplemented, and the next wave adds FILES to internal/store/design
	// rather than editing this declaration.
	//
	// Every write below runs in a SERIALIZABLE transaction and every read in a REPEATABLE READ
	// read-only one; the transaction callback receives the WHOLE repository, so rep.TechCards()
	// and rep.Design() share one transaction. Wave 2's atomic mint depends on that property.
	// Isolation does NOT replace logical idempotency: client_request_id, slot_rev and
	// expected_rev each guard something the isolation level cannot see, namely a retried request
	// and a stale screen.
	Design interface {
		// --- reads -------------------------------------------------------------------
		// GetBand reads the whole band in one read transaction. The aggregates
		// (total_runs, archived_runs, max rrev, colour recipes, hidden_by_run, total batches)
		// are counted IN THAT TRANSACTION over the WHOLE card — counted over the loaded page
		// they would silently truncate the header to what fitted on screen.
		GetBand(ctx context.Context, techCardID, runLimit int) (*entity.DesignBand, error)
		// ListRuns is one keyset page of the history WITH the pictures of that page.
		ListRuns(ctx context.Context, page entity.DesignRunPage) (*entity.DesignRunPageResult, error)
		// GetRun reads one history row with its attempts and pictures.
		GetRun(ctx context.Context, runID int) (*entity.DesignRun, error)
		// GetPicture reads one picture with its media resolved. The split handler needs it
		// BEFORE its transaction, to fetch the original bytes it is about to cut.
		GetPicture(ctx context.Context, pictureID int) (*entity.DesignPicture, error)
		// GetEditLayer reads ONE layer WITH its strokes — the only place strokes are served.
		GetEditLayer(ctx context.Context, techCardID, layerID int) (*entity.DesignEditLayer, error)
		// GetBudget reports today's money bar, with the day computed in the org's timezone.
		GetBudget(ctx context.Context) (entity.DesignBudget, error)
		// AssertMediaNotForeign refuses a media id that belongs to a DIFFERENT tech card.
		//
		// ⚠ IT IS ONE RULE WITH TWO CALLERS, NEVER TWO RULES. The door asks BEFORE it reserves
		// money (a foreign picture must not open a paid run at all), and ImportVector asks again
		// inside its own transaction (where the answer cannot go stale between check and insert).
		// The two cannot drift because there is only one of them — the same argument
		// designRerunParent makes about the parent of a rerun.
		//
		// The rule is NEGATIVE — «not another card's», not «this card's» — because a file freshly
		// uploaded through UploadContentImage belongs to no card at all and is a legal input, while
		// a band picture lives in design_picture and never reaches tech_card_media. A positive rule
		// would refuse both. Ownerless media therefore passes; see the store for the whole argument.
		AssertMediaNotForeign(ctx context.Context, techCardID int, mediaIDs []int) error
		// GetSettings reads the singleton row that IS the band's whole configuration.
		GetSettings(ctx context.Context) (entity.DesignSettings, error)

		// --- the manual path ---------------------------------------------------------
		// SetBenchSlot places, displaces or unmarks a plate under compare-and-set on slot_rev,
		// and gives birth to one of the four silhouette slots on first touch — with an UPSERT,
		// never a select-then-insert. On a mismatch it returns the slot's CURRENT state
		// alongside the refusal so the client can show what actually stands there.
		SetBenchSlot(ctx context.Context, req entity.DesignBenchSlotSet) (*entity.DesignBenchSlot, error)
		// SetDetailKept marks a stale flat detail kept (or unmarks it) against the current views run
		// and plate (0400); the slot comes back with Stale / Kept recomputed. ErrDesignNotFound,
		// ErrDesignNotAFlatDetail, ErrDesignDetailEmpty, ErrDesignDetailNotStale, ErrDesignViewsChanged.
		SetDetailKept(ctx context.Context, req entity.DesignDetailKeptSet) (*entity.DesignBenchSlot, error)
		// DeleteDetailSlot removes an EMPTY detail slot that no version quotes.
		DeleteDetailSlot(ctx context.Context, slotID int) error
		// RegisterBatch files one upload gesture as one batch plus its pictures, optionally
		// placing the first picture into a slot under the same CAS. Idempotent by
		// client_request_id.
		RegisterBatch(ctx context.Context, req entity.DesignBatchRegister) (*entity.DesignBatchResult, error)
		// HidePicture is the only persistent verb for picture invisibility; its four guards read
		// in the same transaction as the update.
		HidePicture(ctx context.Context, pictureID int, hidden bool, actor string) (*entity.DesignPicture, error)
		// UndoEdit / RedoEdit step an edit chain (replaced_by) back or forward (T28 v2): one
		// transaction each — the chain rows locked, a CAS on the current version, undone_at set or
		// cleared, the slots of the old current version moved to the new one.
		UndoEdit(ctx context.Context, req entity.DesignEditChainStepRequest) (*entity.DesignEditChainResult, error)
		RedoEdit(ctx context.Context, req entity.DesignEditChainStepRequest) (*entity.DesignEditChainResult, error)
		// DeletePicture removes a DERIVED picture FOR GOOD with everything derived from it (O-68,
		// D-74): the picture rows children first, the edit layer of the card whose base is one of
		// their media, and by the schema's own hand the asset placements on them. ROWS ONLY, in one
		// SERIALIZABLE transaction — the media rows and the objects behind them are the handler's
		// business after the commit, and the answer carries the media rows as they were read
		// inside the transaction so their urls survive the delete. Refuses picture_not_found and
		// picture_is_root (no derived_from: the plate of a run or a hand upload is hidden, never
		// deleted). Hidden pictures and pictures in a slot go the same way; HidePicture's guards
		// do not apply.
		DeletePicture(ctx context.Context, pictureID int, actor string) (*entity.DesignPictureDeletion, error)
		// MediaHeldDisplayOnly answers, for a set of media ids, WHICH of them some design picture
		// holds as DISPLAY-ONLY (0361, D-24) — on any card: the flag is a statement about the file
		// («never to a paid call»), and the card boundary is somebody else's door. It is the one
		// query the money door asks before reserving a run; an empty input answers empty without
		// touching the base. Ids that no picture holds are simply absent from the answer.
		MediaHeldDisplayOnly(ctx context.Context, mediaIDs []int) ([]int, error)
		// MediaHeldHiddenOnly answers, for a set of media ids, WHICH of them the band holds ONLY
		// as HIDDEN pictures — that is, which files the person has rejected everywhere they
		// appear. The money door asks it beside MediaHeldDisplayOnly and for the same reason: a
		// rejected picture must not reach a paid call. The predicate is «every holder is hidden»,
		// not «some holder is hidden», because hidden is a statement about a PICTURE ROW rather
		// than about the file — see the store for the full argument. Media no picture holds at
		// all is absent from the answer, exactly as a freshly uploaded file is ownerless at the
		// card boundary. An empty input answers empty without touching the base.
		MediaHeldHiddenOnly(ctx context.Context, mediaIDs []int) ([]int, error)
		// MediaProducers answers, for a set of media ids, the design runs that produced a picture
		// holding each one (design_picture.run_id, any card; a crop and a flatten carry their
		// parent's run): the run's kind and, for a cutout, the media it was cut from — M16: a
		// generated picture never feeds a flat. Media no run produced (an upload, a batch picture,
		// a drawing) is absent. An empty input answers empty without touching the base.
		MediaProducers(ctx context.Context, mediaIDs []int) (map[int][]entity.DesignMediaProducer, error)
		// SetPictureSelected marks a picture as CHOSEN, and un-marks it (W-12). It is NOT the
		// other side of HidePicture — hidden says «do not show me this», selected says «this is
		// the one» — and nothing is exclusive: many pictures may be chosen at once.
		SetPictureSelected(ctx context.Context, pictureID int, selected bool, actor string) (*entity.DesignPicture, error)
		// ArchiveRun flips a presentational, reversible flag on a history row.
		ArchiveRun(ctx context.Context, runID int, archived bool, actor string) (*entity.DesignRun, error)
		// SplitPicture files the crops of a composite as siblings under its own row. The byte
		// work happens before the call.
		SplitPicture(ctx context.Context, req entity.DesignSplitRequest) ([]entity.DesignPicture, error)
		// SaveEditLayer stores a vector layer under compare-and-set on its rev.
		SaveEditLayer(ctx context.Context, req entity.DesignEditLayerSave) (*entity.DesignEditLayer, error)
		// FlattenEditLayer files an already-rasterised image as a picture, carrying
		// derived_from, source_class and layer_rev, under CAS on the layer's rev. With
		// ReplacePictureId (0369, O-53) the edit also takes that picture's place in the same
		// transaction: its bench slot moves onto the edit and it is stamped replaced_by.
		FlattenEditLayer(ctx context.Context, req entity.DesignEditLayerFlatten) (*entity.DesignPicture, error)
		// ImportVector files an ALREADY-UPLOADED vector file as an edit layer: the media row keeps
		// the authoritative SVG, the layer keeps its editable projection. IT SPENDS NOTHING (there
		// is no machine vectorisation since 2026-09-29).
		ImportVector(ctx context.Context, req entity.DesignVectorImport) (*entity.DesignEditLayer, error)
		// SetColourPlan replaces the card's WHOLE colour plan under compare-and-set on its rev —
		// the painted views and what each painted colour stands for, in one document. A whole
		// replace rather than a patch for the reason SaveEditLayer already gives about strokes:
		// the plan is one screen's state, and repainting a view removes colours together with
		// their assignments. entity.ErrDesignColourPlanRevMismatch on a stale rev.
		//
		// ⚠ И ЭТО ЖЕ ГЛАГОЛ «ОЧИСТИТЬ»: пустой документ — законное состояние («painted, then
		// cleared»), и он проходит тот же CAS. Отдельный DeleteColourPlan здесь был и УБРАН: он
		// сносил строку по одному tech_card_id, без сверки ревизии, то есть устаревшая вкладка
		// молча стирала двадцать минут чужой покраски — ровно ту потерю, ради запрета которой этот
		// глагол и держит expected_rev.
		SetColourPlan(ctx context.Context, req entity.DesignColourPlanSave) (*entity.DesignColourPlan, error)
		// FlatBenchMedia — view → media of the plate on each side's flat slot (auto parts, 0390).
		// ErrDesignNotFound when the card does not exist.
		FlatBenchMedia(ctx context.Context, cardID int) (map[string]int, error)
		// GetPartsSuggestion — the cached auto-parts answer of one cut of one flat; nil when none.
		GetPartsSuggestion(ctx context.Context, cardID int, view string, baseMediaID int, algoRev string) (*entity.DesignPartsSuggestion, error)
		// SavePartsSuggestion upserts the answer on (card, view, base media, algo rev).
		SavePartsSuggestion(ctx context.Context, in entity.DesignPartsSuggestion) (*entity.DesignPartsSuggestion, error)
		// GetPartsPieces — the card's PARTS pieces list (M6); nil when none. ErrDesignNotFound when
		// the card does not exist.
		GetPartsPieces(ctx context.Context, cardID int) (*entity.DesignPartsPieces, error)
		// SavePartsPiecesRead writes a model's read of the FRONT/BACK plates: the list while no
		// designer edited it, else the proposal; a row that moved since ExpectedRev is left alone.
		// Returns the row after the write.
		SavePartsPiecesRead(ctx context.Context, req entity.DesignPartsPiecesRead) (*entity.DesignPartsPieces, error)
		// SetPartsPieces saves the designer's list under CAS on rev (0 = no row yet) —
		// ErrDesignPartsPiecesRevMismatch on a stale rev.
		SetPartsPieces(ctx context.Context, req entity.DesignPartsPiecesSave) (*entity.DesignPartsPieces, error)
		// GetJoins — the card's current join list (flat route, 0397); nil when none.
		// ErrDesignNotFound when the card does not exist.
		GetJoins(ctx context.Context, cardID int) (*entity.DesignJoins, error)
		// SaveJoins writes the card's join list: ExpectedRev < 0 replaces it (the generator), ≥ 0 is a
		// CAS on rev (the designer; 0 = no list yet) — ErrDesignJoinsRevMismatch on a stale rev.
		SaveJoins(ctx context.Context, req entity.DesignJoinsSave) (*entity.DesignJoins, error)
		// SetReferenceRole states which side of the garment a reference is about; an empty role
		// clears it.
		SetReferenceRole(ctx context.Context, req entity.DesignReferenceRole) (*entity.DesignReference, error)
		// SetReferenceHeld takes a labelled board picture out of the prompt (label_state held) or puts
		// it back (109 §4); ErrDesignNothingToHold when the picture has no settled label.
		SetReferenceHeld(ctx context.Context, req entity.DesignReferenceHold) (*entity.DesignReference, error)
		// ListReferences — the card's design_reference rows in every label state (101).
		ListReferences(ctx context.Context, cardID int) ([]entity.DesignReference, error)
		// BeginBoardLabel claims a board picture for a model label (a pending row); false = nothing
		// to do. A person's row is never claimed (101-MOODBOARD-ROLES).
		BeginBoardLabel(ctx context.Context, req entity.DesignBoardLabelBegin) (bool, error)
		// FinishBoardLabel writes a model's answer over its still-pending model row (a person's tap
		// meanwhile wins: nil, nil); a detail may mint a made_by_model slot in the same transaction.
		FinishBoardLabel(ctx context.Context, req entity.DesignBoardLabel) (*entity.DesignReference, error)
		// DropBoardLabels deletes the model rows of the named pictures and the model-made detail
		// slots left empty; returns how many slots went.
		DropBoardLabels(ctx context.Context, cardID int, mediaIDs []int) (int, error)
		// UpsertAsset writes ONE shelf row of the card — a cloth, a pattern or a piece of
		// hardware (0354) — creating it when AssetId is 0 and replacing it otherwise. One verb
		// because the screen has one gesture; a second would be a second place to forget the
		// ordinal or the parentage.
		UpsertAsset(ctx context.Context, req entity.DesignAssetUpsert) (*entity.DesignAsset, error)
		// DeleteAsset removes ONE shelf row and reports how many marks on flats went with it —
		// counted BEFORE the delete, because the cascade leaves nothing to count afterwards. A
		// techCardID of 0 addresses the asset by its own id, exactly as DeleteDetailSlot does.
		DeleteAsset(ctx context.Context, techCardID, assetID int) (int, error)
		// SetAssetColorway says which colourway wears this asset as its fabric (0357); ColorwayId 0
		// unassigns. Single-select: the assignment is taken off every other asset of the card in the
		// same transaction. entity.ErrDesignColorwayForbidden on kind=hardware,
		// entity.ErrDesignForeignColorway on a colourway of another card, entity.ErrDesignNotFound on
		// an asset of another card.
		SetAssetColorway(ctx context.Context, req entity.DesignAssetColorwaySet) (*entity.DesignAsset, error)
		// SetAssetBinding says which asset is the fabric of one (colourway, BOM line) pair (0368);
		// AssetId 0 unbinds, and unbinding a pair that wears nothing is OK. Single-select per pair
		// (an upsert on the pair's unique key); design_asset.colorway_id is not touched.
		// entity.ErrDesignColorwayForbidden on kind=hardware, entity.ErrDesignForeignColorway /
		// entity.ErrDesignForeignBomLine on a colourway / BOM line of another card,
		// entity.ErrDesignNotFound on an asset of another card. Returns nil after an unbind.
		SetAssetBinding(ctx context.Context, req entity.DesignAssetBindingSet) (*entity.DesignAssetBinding, error)
		// SetAssetPlacement puts ONE mark on ONE flat, or moves an existing one. Both ends are
		// checked against the same card in the write transaction: design_asset_placement carries
		// no tech_card_id, so its two foreign keys can each be satisfied by another style's row.
		SetAssetPlacement(ctx context.Context, req entity.DesignAssetPlacementSet) (*entity.DesignAssetPlacement, error)
		// DeleteAssetPlacement takes ONE mark off a flat and leaves the asset on its shelf:
		// unmarking and removing are different acts.
		DeleteAssetPlacement(ctx context.Context, techCardID, placementID int) error
		// --- the generative half: signatures frozen now, bodies next wave --------------
		StartRun(ctx context.Context, req entity.DesignRunStart) (*entity.DesignRunStarted, error)
		ClaimRuns(ctx context.Context, n int, lease time.Duration, claimToken string) ([]entity.DesignRun, error)
		ReviveExpiredRuns(ctx context.Context) (int, error)
		// CloseOverdueRuns closes capped image runs past their wall-clock cap (timed_out /
		// landing_failed / cancelled) and releases their reserve.
		CloseOverdueRuns(ctx context.Context, req entity.DesignOverdueSweep) (int, error)
		// CapClaim shortens a live claim (the holder's token) to end `within` from now.
		CapClaim(ctx context.Context, runID int, claimToken string, within time.Duration) error
		// RecordRunPrompt writes the COMPOSED prompt the worker is about to send onto the run row,
		// claim-guarded, BEFORE the first attempt — so the history carries the sent text itself
		// rather than a reconstruction that could drift from it.
		RecordRunPrompt(ctx context.Context, runID int, claimToken, prompt string) error
		StartAttempt(ctx context.Context, req entity.DesignAttemptStart) (*entity.DesignRunAttempt, error)
		FinishAttempt(ctx context.Context, req entity.DesignAttemptFinish) error
		CompleteRun(ctx context.Context, req entity.DesignRunComplete) (*entity.DesignRun, error)
		FailRun(ctx context.Context, req entity.DesignRunFail) (*entity.DesignRun, error)
		CancelRun(ctx context.Context, runID int, actor string) (*entity.DesignRun, error)
	}

	// PatternProjects stores the metadata and immutable payload references of the standalone Lekalo
	// editor. Payload bytes live in PatternProjectObjects, never in MySQL.
	PatternProjects interface {
		ListPatternProjects(ctx context.Context, techCardID, limit, offset int) ([]entity.PatternProject, error)
		GetPatternProject(ctx context.Context, id string, revision uint32) (*entity.PatternProjectDocument, error)
		SavePatternProject(ctx context.Context, save entity.PatternProjectSave, revisionLimit int) (*entity.PatternProject, []string, error)
		ListPatternProjectRevisions(ctx context.Context, id string) ([]entity.PatternProjectRevision, error)
		AttachPatternProject(ctx context.Context, id string, techCardID int, expectedLockVersion uint64, actor string) (*entity.PatternProject, error)
		DetachPatternProject(ctx context.Context, id string, expectedLockVersion uint64, actor string) (*entity.PatternProject, error)
		DeletePatternProject(ctx context.Context, id string, expectedLockVersion uint64, actor string) (*entity.PatternProject, error)
	}

	// PatternProjectObjects is the narrow private-object surface for opaque project ZIPs.
	PatternProjectObjects interface {
		UploadPatternProjectObject(ctx context.Context, projectID string, payload []byte) (string, error)
		GetPatternProjectObject(ctx context.Context, objectKey string) ([]byte, error)
		RemovePatternProjectObjects(ctx context.Context, objectKeys ...string) error
	}

	Repository interface {
		Products() Products
		Hero() Hero
		Campaigns() Campaigns
		Order() Order
		StorefrontAccount() StorefrontAccount
		Membership() Membership
		Promo() Promo
		Models() Models
		Fittings() Fittings
		Tasks() Tasks
		Files() Files
		Fulfillment() Fulfillment
		TechCards() TechCards
		ProductionRuns() ProductionRuns
		MaterialStock() MaterialStock
		Accounting() Accounting
		Samples() Samples
		Admin() Admin
		Cache() Cache
		Dictionary() Dictionary
		Mail() Mail
		Archive() Archive
		GA4Data() GA4DataStore
		BQCache() BQCacheStore
		SyncStatus() SyncStatusStore
		Subscribers() Subscribers
		Metrics() Metrics
		Inventory() Inventory
		Retention() Retention
		Analytics() Analytics
		Media() Media
		Library() Library
		TechCardFiles() TechCardFiles
		Settings() Settings
		Workshop() Workshop
		AI() AI
		Support() Support
		Language() Language
		PatternObjects() PatternObjects
		PatternProjects() PatternProjects
		Design() Design
		Tx(ctx context.Context, f func(context.Context, Repository) error) error
		TxBegin(ctx context.Context) (Repository, error)
		TxCommit(ctx context.Context) error
		TxRollback(ctx context.Context) error
		Now() time.Time
		InTx() bool
		Close()
		IsErrUniqueViolation(err error) bool
		IsErrForeignKeyViolation(err error) bool
		IsErrorRepeat(err error) bool
		DB() DB
	}

	Cache interface {
		GetDictionaryInfo(ctx context.Context) (*entity.DictionaryInfo, error)
	}

	// Dictionary is the write/manage surface for the controlled merch dictionaries (R9). Every mutation
	// carries an optimistic expected_version (0 opts out) and returns the namespace's new
	// dictionary_revision, bumped in the same transaction as the change.
	Dictionary interface {
		GetDictionaryRevisions(ctx context.Context) (map[entity.DictionaryNamespace]int64, error)

		ListColors(ctx context.Context, includeArchived bool) ([]entity.Color, error)
		CreateColor(ctx context.Context, code, name, hex string, expectedVersion int64) (entity.Color, int64, error)
		UpdateColor(ctx context.Context, code, name, hex string, expectedVersion int64) (int64, error)
		ArchiveColor(ctx context.Context, code string, expectedVersion int64) (int64, error)

		ListCollections(ctx context.Context, includeArchived bool) ([]entity.CollectionDict, error)
		CreateCollection(ctx context.Context, name string, expectedVersion int64) (entity.CollectionDict, int64, error)
		UpdateCollection(ctx context.Context, id int, name string, expectedVersion int64) (int64, error)
		ArchiveCollection(ctx context.Context, id int, expectedVersion int64) (int64, error)

		ListTags(ctx context.Context, includeArchived bool) ([]entity.TagDict, error)
		CreateTag(ctx context.Context, name string, expectedVersion int64) (entity.TagDict, int64, error)
		UpdateTag(ctx context.Context, id int, name string, expectedVersion int64) (int64, error)
		ArchiveTag(ctx context.Context, id int, expectedVersion int64) (int64, error)

		ListFibers(ctx context.Context, includeArchived bool) ([]entity.Fiber, error)
		CreateFiber(ctx context.Context, code, name string, labelNames map[string]string, expectedVersion int64) (entity.Fiber, int64, error)
		ArchiveFiber(ctx context.Context, code string, expectedVersion int64) (int64, error)
		// UpsertFiberLabelTranslations replaces the fibre's care-label names as a whole set (labelNames
		// already normalised) and sets animal_non_textile when the pointer is non-nil.
		UpsertFiberLabelTranslations(ctx context.Context, code string, labelNames map[string]string, animalNonTextile *bool, expectedVersion int64) (entity.Fiber, int64, error)

		ListCountries(ctx context.Context, activeOnly bool) ([]entity.Country, error)
		SetCountryActive(ctx context.Context, code string, active bool, expectedVersion int64) (int64, error)

		// Already-used values of a free-text column group, folded by normalisation key and ranked
		// against query (entity.RankUsedValues); limit is clamped to [1, 50], 0 = 20.
		ListUsedValues(ctx context.Context, group entity.UsedValueGroup, query string, limit int) ([]entity.UsedValue, error)
		// RenameUsedValue rewrites every spelling of key(from) to `to` across the group's columns in
		// one transaction; frozen places are skipped and counted.
		RenameUsedValue(ctx context.Context, group entity.UsedValueGroup, from, to, actor string) (entity.UsedValueRenameResult, error)
		// Colourway display name + main hex (entity.ColorwayMainHex) for read-only labels.
		ColorwayFacesByID(ctx context.Context, ids []int) (map[int]entity.ColorwayFace, error)
	}

	// DB represents database interface.
	DB interface {
		BeginTxx(ctx context.Context, opts *sql.TxOptions) (*sqlx.Tx, error)
		ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error)

		// sqlx methods
		GetContext(ctx context.Context, dest interface{}, query string, args ...interface{}) error
		NamedExecContext(ctx context.Context, query string, arg interface{}) (sql.Result, error)
		NamedQuery(query string, arg interface{}) (*sqlx.Rows, error)
		PrepareNamedContext(ctx context.Context, query string) (*sqlx.NamedStmt, error)
		PreparexContext(ctx context.Context, query string) (*sqlx.Stmt, error)
		QueryRowxContext(ctx context.Context, query string, args ...interface{}) *sqlx.Row
		QueryxContext(ctx context.Context, query string, args ...interface{}) (*sqlx.Rows, error)
		SelectContext(ctx context.Context, dest interface{}, query string, args ...interface{}) error
	}

	FileStore interface {
		UploadContentImage(ctx context.Context, rawB64Image, folder, imageName string) (*pb_common.MediaFull, error)
		// ReplaceContentImage runs UploadContentImage's pipeline (new object keys) but writes the
		// result into media row mediaID instead of a new row (Media.ReplaceMediaPicture). The old
		// objects stay in the bucket. A missing row wraps entity.ErrMediaNotFound and the new
		// objects are removed.
		ReplaceContentImage(ctx context.Context, mediaID int, rawB64Image, folder, imageName string) (*pb_common.MediaFull, error)
		// UploadContentImageBytes is UploadContentImage for raw bytes (a direct upload's staged
		// object): same re-encoding pipeline, same ceilings expressed for a decoded payload.
		UploadContentImageBytes(ctx context.Context, raw []byte, declaredContentType, folder, imageName string) (*pb_common.MediaFull, error)
		// PresignDirectUpload mints the object key of a direct upload (kind library | content |
		// archive; importID for archive only) and a presigned PUT with a signed Content-Type.
		PresignDirectUpload(ctx context.Context, kind, ext, contentType, importID string) (objectKey, url string, expiresAt time.Time, err error)
		// StatDirectUpload is the stored size of a presigned object (bucket.ErrDirectUploadMissing
		// when it was never PUT). Only direct-upload keys of the ctx team are accepted, here and in
		// OpenDirectUpload / DiscardDirectUpload.
		StatDirectUpload(ctx context.Context, objectKey string) (int64, error)
		// OpenDirectUpload streams a presigned object back.
		OpenDirectUpload(ctx context.Context, objectKey string) (io.ReadCloser, error)
		// DiscardDirectUpload removes a presigned object that was never admitted to the meter.
		DiscardDirectUpload(ctx context.Context, objectKey string) error
		// AdmitDirectUpload counts n stored bytes to the ctx team (bucket.ErrStorageFull refuses);
		// ReleaseDirectUpload gives an admission back.
		AdmitDirectUpload(ctx context.Context, n int64) error
		ReleaseDirectUpload(ctx context.Context, n int64)
		// StorageRoomFor answers bucket.ErrStorageFull when n more bytes would not fit the team's cap.
		StorageRoomFor(ctx context.Context, n int64) error
		// UploadContentVideo uploads mp4 video to bucket
		UploadContentVideo(ctx context.Context, raw []byte, folder, videoName, contentType string) (*pb_common.MediaFull, error)
		// UploadPatternFile uploads a raw cut pattern (выкройка) — PDF or DXF, sniffed from
		// the bytes — and returns its url and stored byte size. The object extension
		// (.pdf / .dxf) carries the file type. The file is kept out of the media library.
		UploadPatternFile(ctx context.Context, raw []byte, objectName string) (string, int64, error)
		// UploadLabelPDF durably stores a carrier shipping-label PDF (whose provider URL expires)
		// and returns its CDN url and stored byte size. Kept out of the media library.
		UploadLabelPDF(ctx context.Context, raw []byte, objectName string) (string, int64, error)
		// PresignPatternObject returns a short-lived presigned GET url for a managed
		// pattern object key, targeting the ORIGIN endpoint (presigned requests never
		// pass the CDN — SigV4 binds the Host). The expiry is snapped to a deterministic
		// window so the url string is stable within it (browser HTTP cache; no
		// <object>/viewer remounts). download=true adds a content-disposition=attachment
		// response override.
		PresignPatternObject(ctx context.Context, objectKey string, download bool, downloadName string) (url string, expiresAt time.Time, err error)
		// UploadLibraryObject streams a files-library payload into a PRIVATE object
		// and returns its key, the hex sha256 computed from the stream, and the byte
		// count. Privacy here is the ABSENCE of the public-read acl the media/pattern/
		// label uploads set — these files never belong on the public CDN. The hash is
		// computed server-side because the bytes pass through us anyway, so there is
		// no reason to trust a client-supplied one.
		UploadLibraryObject(ctx context.Context, r io.Reader, contentType, ext string) (objectKey, sha256hex string, size int64, err error)
		// UploadLibraryPreview stores the small browser-rendered preview image for a
		// library file under the same privacy rules.
		UploadLibraryPreview(ctx context.Context, raw []byte, ext string) (objectKey string, err error)
		// PresignLibraryObject returns a presigned GET url for a managed files-library
		// key, with the same window-snapping (and therefore url stability) as
		// PresignPatternObject. Reachable only from RBAC-gated admin handlers: the
		// stability that the memoization buys is for the panel's <object> embeds.
		PresignLibraryObject(ctx context.Context, objectKey string, download bool, downloadName string) (url string, expiresAt time.Time, err error)
		// PresignLibraryObjectShortLived is the same signature for the UNAUTHENTICATED
		// public route /api/f/{token}: no window snapping, no memoization, minutes of
		// life. Separate from the method above because the memoized window url survives
		// «пересоздать ссылку» and the ttl chip by up to 12 hours — on the panel that is
		// a cache, on a link copied into a messenger that is an unrevokable url.
		PresignLibraryObjectShortLived(ctx context.Context, objectKey string, download bool, downloadName string) (url string, expiresAt time.Time, err error)
		// GetLibraryObject reads a PRIVATE library object into memory. Единственное чтение объекта
		// во всём бакете, и оно появилось ради одного случая: текст заметки едет клиенту по RPC, а
		// не подписанной ссылкой — text/markdown не в inline-allowlist, и fetch подписанного URL из
		// JS упирается в CORS бакета (грабли выкроек).
		//
		// Гардов ровно столько же, сколько у PresignLibraryObject, и по той же причине: ключ
		// приходит ТОЛЬКО из строки БД, обязан лежать под files-library/, и читается не больше
		// потолка заметки. Метод не должен УМЕТЬ вытащить произвольный объект бакета — чужой
		// префикс и превышение размера это отказ, а не усечение.
		GetLibraryObject(ctx context.Context, objectKey string) ([]byte, error)
		// GetLibraryObjectWithin is GetLibraryObject with the caller's own ceiling: the same
		// guards, and over the limit is still a refusal rather than a truncation.
		GetLibraryObjectWithin(ctx context.Context, objectKey string, limit int64) ([]byte, error)
		// OpenLibraryObject opens one private files-library object for streaming. The key must
		// come from a database row and passes the same segment/source guards as GetLibraryObject.
		OpenLibraryObject(ctx context.Context, objectKey string) (io.ReadCloser, int64, error)
		// RemoveObjectsByKeys best-effort deletes objects addressed by KEY rather than
		// url. DeleteObjects takes urls, which library files do not store — they keep
		// keys, because a private object has no durable url to keep.
		RemoveObjectsByKeys(ctx context.Context, keys ...string) error
		// GetBaseFolder returns the base folder for the bucket
		GetBaseFolder() string
		// DeleteObjects best-effort removes the S3 objects behind the given media URLs
		// (empty and duplicate URLs are ignored). Used so deleting a media row or a
		// partially-failed variant upload does not orphan public CDN objects.
		DeleteObjects(ctx context.Context, urls ...string) error
		// GetManagedObject opens a bucket object for STREAMING and returns its size. It is
		// what puts media and pattern bytes into a tech-card archive (a link to a foreign
		// host is not an export). The key must sit in a segment this method is allowed to
		// read — media base folder, tech-card-patterns, techcard-archives,
		// techcard-imports, with files-library explicitly excluded because it has its own
		// reader and its own read cap. A foreign prefix is refused BEFORE any S3 call.
		// The key comes ONLY from a DB row (media.url via the managed-url parser), never
		// from a request: the segment gate narrows what is reachable, it does not tell our
		// object from someone else's inside the folder.
		GetManagedObject(ctx context.Context, objectKey string) (io.ReadCloser, int64, error)
		// UploadArchiveObject streams an exported tech-card zip into a PRIVATE object and
		// returns its key. Private is the ABSENCE of the public-read acl the media/pattern/
		// label paths set: an archive carries a whole tech card and must never be publicly
		// addressable — it is reachable only through a short-lived presigned GET.
		UploadArchiveObject(ctx context.Context, r io.Reader, name string) (objectKey string, err error)
		// UploadImportObject streams an archive accepted for import into
		// techcard-imports/<importID>.zip and returns the key (stored in
		// tech_card_import.object_key). The 256 MiB ceiling is enforced here as well as on
		// the HTTP route: a stream of unknown length has no bound of its own.
		UploadImportObject(ctx context.Context, r io.Reader, importID string) (objectKey string, err error)
		// PresignArchiveObject returns a presigned GET for an archive object, valid for
		// ttl (callers pass 10 minutes — owner decision B-5). Only the techcard-archives
		// segment can be signed, and unlike PresignPatternObject there is no window
		// snapping and no memoization: those buy a stable url string for the panel's
		// <object> embeds, and the price (a url that outlives revocation by up to 12h) is
		// not payable for a full card export.
		PresignArchiveObject(ctx context.Context, objectKey string, ttl time.Duration) (url string, expiresAt time.Time, err error)
		// GetImportObjectReaderAt materializes an uploaded import archive as the io.ReaderAt
		// zip.NewReader needs, plus the Close that releases it. *minio.Object does implement
		// io.ReaderAt, but every ReadAt is a separate ranged GET, and zip reads in 4-32 KiB
		// chunks — so the object is downloaded once, streaming, into a temp file instead.
		GetImportObjectReaderAt(ctx context.Context, objectKey string) (ReaderAtCloser, int64, error)
		// ListObjectsOlderThan returns the keys in an archive segment last modified
		// STRICTLY before cutoff; the pair to RemoveObjectsByKeys, split from it so the
		// selection can be checked without deleting. The boundary is an INSTANT, not an
		// age, and that is the point: the cleanup tick reads the clock once and hands the
		// same instant to this listing and to ExpireStaleTechCardImports, so the two halves
		// cannot drift apart. An implementation that derived the boundary from its own
		// time.Now() would break that promise silently. Only techcard-archives and
		// techcard-imports may be listed — that gate is what makes "the cleanup worker
		// touches nothing else" true by construction.
		ListObjectsOlderThan(ctx context.Context, segment string, cutoff time.Time) ([]string, error)
		// UploadContentImageVerbatim stores a picture whose FULL-SIZE object must be the bytes
		// it was handed, byte-for-byte, and derives the compressed/thumbnail variants from
		// them. UploadContentImage re-encodes every JPEG/PNG/WebP into a fresh full-size WebP,
		// so media.content_hash — the sha of the full-size object as stored — describes bytes
		// that did not exist before the upload. That is fatal for the tech-card archive, whose
		// de-duplication is exactly the comparison of the archive's sha against that column: a
		// re-imported archive would never match, would store every picture again, and would add
		// another lossy generation each time. Same byte/pixel/dimension ceilings as the
		// re-encoding path, all read from the header; JPEG, PNG, WebP and GIF only.
		UploadContentImageVerbatim(ctx context.Context, raw []byte, folder, imageName string) (*pb_common.MediaFull, error)
		// UploadContentNonRaster stores a media file that is NOT a picture — today an SVG
		// vector or a GLB model — as ONE verbatim object plus a media row whose three url
		// slots all point at it (the shape the video path already uses, and the reason the
		// row is visible to GetMediaById / the library / GetMediaUsage without a new
		// column). No migration is involved: the media table has never carried a content
		// type, and the object extension is where the file type lives.
		//
		// THE DECLARED TYPE IS CHECKED AGAINST THE BYTES, and for SVG the check is
		// svgcheck.InspectSVG: these bytes are served from our own public host and an SVG is
		// a document, so <script>, on*/javascript: attributes, <foreignObject> and declared
		// XML entities are refused rather than scrubbed. A GLB is verified through its
		// container header, which also catches a truncated download. Both types have a
		// LOUD byte ceiling — an oversized payload is an error, never a stored prefix.
		UploadContentNonRaster(ctx context.Context, raw []byte, contentType, folder, objectName string) (*pb_common.MediaFull, error)
		// UploadContentModel stores a GLB model AND the raster preview that stands in for it as
		// ONE media row (round 18, D-29): the full-size slot is the .glb (verified through its
		// container header exactly as UploadContentNonRaster does, content_hash = its sha), the
		// compressed and thumbnail slots are the preview's variants (a WebP and a 1080px
		// thumbnail, real dimensions, a blurhash). The preview is checked by its bytes — JPEG,
		// PNG or WebP by magic, header ceilings, a real decode — before either file is stored,
		// and a failure after the model went up takes the model back: one call, one row, or
		// nothing. An empty preview delegates to UploadContentNonRaster, so a model without a
		// preview keeps the shape every model uploaded before this verb has.
		UploadContentModel(ctx context.Context, raw, preview []byte, folder, objectName string) (*pb_common.MediaFull, error)
	}

	// ReaderAtCloser is what zip.NewReader needs plus the Close that releases whatever
	// backs it. It lives here rather than in the bucket package because FileStore is
	// declared here and bucket imports dependency, not the other way round.
	ReaderAtCloser interface {
		io.ReaderAt
		io.Closer
	}

	RevalidationService interface {
		RevalidateAll(ctx context.Context, revalidationData *dto.RevalidationData) error
	}

	// Tracker is an external shipment-tracking provider (AfterShip). RegisterTracking makes the
	// provider start monitoring a shipment (so it emits delivery webhooks); GetTrackingStatus
	// polls the current normalized status (the delivery-sync worker's reconcile path). Behind an
	// interface per the external-dependency convention; a disabled no-op impl is used when no API
	// key is configured.
	Tracker interface {
		RegisterTracking(ctx context.Context, slug, trackingNumber string) error
		GetTrackingStatus(ctx context.Context, slug, trackingNumber string) (entity.TrackingStatus, error)
	}

	// LabelProvider is an external shipping-label provider (Sendcloud). CreateLabel announces a
	// shipment and returns the carrier tracking number + the decoded label PDF bytes (Sendcloud
	// returns the label inline as base64). Behind an interface per the external-dependency
	// convention; a disabled no-op impl (methods return entity.ErrLabelsDisabled) is used when no
	// API keys are set, so callers fall back to manual tracking-number entry.
	LabelProvider interface {
		// Enabled reports whether the provider is configured (API keys present). When false the
		// UI hides label generation and operators enter tracking numbers manually.
		Enabled() bool
		CreateLabel(ctx context.Context, req entity.LabelRequest) (*entity.LabelResult, error)
		// GetShippingOptions fetches the shipping options (carrier + service + quote) available for a
		// parcel, so an operator can pick one before generating. Returns entity.ErrLabelsDisabled when disabled.
		GetShippingOptions(ctx context.Context, req entity.OptionsRequest) ([]entity.ShippingOption, error)
		// VoidLabel cancels a previously announced parcel with the carrier (by Sendcloud parcel id)
		// so it is no longer billable/usable. Returns entity.ErrLabelsDisabled when disabled.
		VoidLabel(ctx context.Context, carrierShipmentID string) error
		// SchedulePickup books a carrier pickup for the day (Sendcloud's end-of-day handover
		// equivalent; v3 has no generic manifest API). Returns entity.ErrLabelsDisabled when disabled.
		SchedulePickup(ctx context.Context, req entity.PickupRequest) (*entity.PickupResult, error)
	}

	Mailer interface {
		SendCampaignTest(ctx context.Context, rep Repository, to, subject, htmlBody, textBody string) error
		CampaignDispatchConfigured() error
		CampaignSendingDisabled() bool
		CampaignEnvelope(campaign *entity.EmailCampaignFull) (string, *string, error)
		CampaignUnsubscribeURL(topic entity.EmailCampaignTopic, email string) (string, error)
		// CampaignFooterStrings resolves the localized campaign-footer labels for a recipient's
		// language (from the transactional catalog) so campaign emails aren't hardcoded English.
		CampaignFooterStrings(languageID int, langs []entity.Language) entity.EmailFooterStrings
		BuildCampaignSendRequest(to string, snapshot entity.EmailCampaignRenderSnapshot, htmlBody, textBody, unsubscribeURL string) (resend.SendEmailRequest, error)
		SendCampaignBatch(ctx context.Context, requests []resend.SendEmailRequest, idempotencyKey string, beforePost func() error) ([]string, error)
		SendNewSubscriber(ctx context.Context, rep Repository, to string) error
		QueueNewSubscriber(ctx context.Context, rep Repository, to string) error
		SendOrderConfirmation(ctx context.Context, rep Repository, to string, orderDetails *dto.OrderConfirmed) error
		QueueOrderConfirmation(ctx context.Context, rep Repository, to string, orderDetails *dto.OrderConfirmed) error
		SendOrderCancellation(ctx context.Context, rep Repository, to string, orderDetails *dto.OrderCancelled) error
		SendOrderShipped(ctx context.Context, rep Repository, to string, shipmentDetails *dto.OrderShipment) error
		SendOrderDelivered(ctx context.Context, rep Repository, to string, deliveryDetails *dto.OrderDelivered) error
		SendRefundInitiated(ctx context.Context, rep Repository, to string, refundDetails *dto.OrderRefundInitiated) error
		SendPendingReturn(ctx context.Context, rep Repository, to string, details *dto.OrderPendingReturn) error
		SendPromoCode(ctx context.Context, rep Repository, to string, promoDetails *dto.PromoCodeDetails) error
		SendBackInStock(ctx context.Context, rep Repository, to string, productDetails *dto.BackInStock) error
		QueueAccountLogin(ctx context.Context, rep Repository, to string, otpCode string, magicLinkURL string) error
		QueueTierUpgrade(ctx context.Context, rep Repository, to string, data *dto.TierChangeEmail) error
		QueueTierDowngrade(ctx context.Context, rep Repository, to string, data *dto.TierChangeEmail) error
		QueueDowngradeReminder(ctx context.Context, rep Repository, to string, data *dto.TierChangeEmail) error
		QueueTierRollback(ctx context.Context, rep Repository, to string, data *dto.TierChangeEmail) error
		QueueFirstPurchaseThanks(ctx context.Context, rep Repository, to string, data *dto.TierChangeEmail) error
		QueueUnsubscribeConfirmation(ctx context.Context, rep Repository, to string, data *dto.UnsubscribeConfirmationEmail) error
		QueueBirthdayGift(ctx context.Context, rep Repository, to string, data *dto.BirthdayEmail) error
		QueueEventInvite(ctx context.Context, rep Repository, to string, data *dto.MemberCustomEmail) error
		QueueHackerInvite(ctx context.Context, rep Repository, to string, data *dto.HackerInviteEmail) error
		Start(ctx context.Context) error
		Stop() error
	}

	Sender interface {
		PostEmails(ctx context.Context, body resend.SendEmailRequest, reqEditors ...resend.RequestEditorFn) (*http.Response, error)
		PostEmailsBatch(ctx context.Context, body resend.PostEmailsBatchJSONRequestBody, reqEditors ...resend.RequestEditorFn) (*http.Response, error)
	}

	// Translator localizes short marketing/UI strings between locales via an LLM (OpenRouter).
	// Backs the admin auto-translate-campaign action. Enabled reports whether it is configured;
	// Translate returns a same-length, same-order slice, degrading a broken-markup item to source.
	Translator interface {
		Enabled() bool
		Translate(ctx context.Context, sourceLocale, targetLocale string, items []string) ([]string, error)
	}

	PaymentPool interface {
		AddPaymentExpiration(ctx context.Context, poid entity.PaymentOrderUUID) error
		RemovePaymentExpiration(orderId int) error
		Start(ctx context.Context) error
	}

	// StockReservationManager handles temporary stock holds
	StockReservationManager interface {
		Release(ctx context.Context, orderUUID string)
	}
)
