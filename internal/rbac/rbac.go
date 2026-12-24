// Package rbac defines the admin-panel section catalog and the mapping from
// admin gRPC methods to the section + access level they require. It is the
// single source of truth shared by the auth interceptor (which enforces access)
// and the admin service (which lets super-admins grant per-section access).
//
// Enforcement is stateless: an account's permissions are embedded in its JWT at
// login, and the interceptor authorizes each call from those claims alone. This
// package only maps methods to requirements; it holds no per-account state.
package rbac

import (
	"strings"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
)

// MethodPrefix is the gRPC full-method prefix for the admin service. A full
// method looks like "/admin.AdminService/UpsertProduct".
const MethodPrefix = "/admin.AdminService/"

// Section keys. These strings are stored verbatim in the admin_permission table
// and embedded in JWT claims, so they must stay stable.
const (
	SectionProducts = "products"
	SectionPromo    = "promo"
	SectionOrders   = "orders"
	// SectionFulfillment governs the orders-fulfillment board: assign/notes/
	// checklist annotations and the ship/deliver transitions. It is separate from
	// SectionOrders so a warehouse role can fulfill orders without the broader
	// orders:write (which also grants refunds and cancellations).
	SectionFulfillment = "fulfillment"
	SectionAnalytics   = "analytics"
	SectionContent     = "content"
	SectionHero        = "hero"
	SectionArchive     = "archive"
	SectionCampaigns   = "email_campaigns"
	SectionModels      = "models"
	SectionFittings    = "fittings"
	// SectionDictionaries governs the controlled merch dictionaries (R9): collection, colour, tag
	// and the closed ISO country list — their dedicated management screens (List/Create/Update/
	// Archive/SetActive). Curating a dictionary is a SEPARATE right from editing the catalog that
	// consumes it (Q5: "создание Collection — отдельное право словарей"), so a catalog editor can no
	// longer silently pollute the collection/colour vocabulary. Catalog pickers are unaffected: the
	// flat read used by the product/tech-card UI is the allowlisted GetDictionary, not these RPCs.
	SectionDictionaries = "dictionaries"
	SectionTechCards    = "tech_cards"
	SectionProduction   = "production"
	// SectionInventory governs the material warehouse (new-flow NF-01): on-hand stock, receipts,
	// issues, adjustments and the movement ledger. Quantities are gated by this section; the money
	// on those responses (unit costs, valuation) is additionally gated by SectionCosting — a
	// warehouse role can hold inventory:read for balances without seeing their value.
	SectionInventory = "inventory"
	// SectionCosting is a FIELD-SHAPING section, not a method gate: no RPC is mapped
	// to it as a primary section in methodRequirements (it is only the Alt of GetStyleEconomics, the
	// card page's money tab). Instead the admin service strips confidential cost
	// fields (tech-card costing block + BOM purchase prices, product cost_price, margin/
	// COGS on metrics, release unit cost) from responses when the account lacks
	// costing:read, and rejects writes that set cost data without costing:write. A
	// content manager can hold tech_cards:read for sketches/sizes without seeing money.
	// This is the first "a permission redacts fields, not methods" precedent — future
	// financial fields (materials, production runs, dev costs) should classify here too.
	SectionCosting = "costing"
	SectionTasks   = "tasks"
	// SectionFiles governs the files library: shared internal documents (mockups,
	// design guidelines, icons, 3D parts, spreadsheets), their topic labels, and
	// attaching them to tasks.
	//
	// Note there is exactly ONE section for the whole library, so everything in it
	// is visible to everyone holding files:read. That is why the seed topics in
	// migration 0312 deliberately omit `legal` and `finance` — a library that
	// cannot keep a secret should not advertise places to put one.
	//
	// The multipart upload endpoint (POST /api/files/upload) is NOT an RPC and so
	// is absent from methodRequirements; it enforces files:write inside the
	// handler instead. See internal/apisrv/admin/files_upload.go.
	SectionFiles      = "files"
	SectionSettings   = "settings"
	SectionSupport    = "support"
	SectionMembership = "membership"
	// SectionAccounts governs the account-management RPCs themselves. Only a
	// super-admin or an account with accounts:write may create/edit accounts.
	SectionAccounts = "accounts"
	// SectionAccounting governs the double-entry ledger: chart of accounts, journal
	// (incl. manual entries), period close and accounting reports. Reports expose the
	// same confidential figures as SectionCosting, so grant together in practice.
	SectionAccounting = "accounting"
)

// SectionInfo describes a section for the admin UI's permission picker.
type SectionInfo struct {
	Key         string
	Title       string
	Description string
}

// catalog is the ordered list of grantable sections shown in the UI. Order is
// intentional (mirrors the admin panel navigation).
var catalog = []SectionInfo{
	{SectionProducts, "Products", "Catalog: products, stock and stock history."},
	{SectionPromo, "Promo codes", "Promotional codes."},
	{SectionOrders, "Orders", "Orders, refunds, tracking, cancellations, custom orders."},
	{SectionFulfillment, "Fulfillment", "Orders-fulfillment board: assignee, packing checklist, ship and deliver."},
	{SectionAnalytics, "Analytics", "Business metrics, inventory targets, channel spend."},
	{SectionContent, "Content / media", "Media library: images, videos, patterns."},
	{SectionHero, "Hero", "Homepage hero and background."},
	{SectionArchive, "Archive", "Archive entries."},
	{SectionCampaigns, "Email campaigns", "Email campaign and audience-segment definitions."},
	{SectionModels, "Models", "Fit models."},
	{SectionFittings, "Fittings", "Fitting sessions."},
	{SectionDictionaries, "Dictionaries", "Controlled merch dictionaries: collections, colours, tags, countries. Managing them is separate from editing the catalog that uses them."},
	{SectionTechCards, "Tech cards", "Tech cards / tech packs."},
	{SectionProduction, "Production", "Production runs: plan, receive, plan/fact costs."},
	{SectionInventory, "Inventory", "Material warehouse: on-hand stock, receipts, issues, adjustments and valuation."},
	{SectionCosting, "Costing", "Confidential cost of goods: tech-card costing & BOM prices, product cost, margin/COGS analytics. Redacts fields, does not hide screens."},
	{SectionTasks, "Tasks", "Internal team kanban board."},
	{SectionFiles, "Files", "Files library: shared documents, mockups and guidelines; topics and task attachments."},
	{SectionSettings, "Settings", "Store settings and shipment carriers."},
	{SectionSupport, "Support", "Support tickets and reviews."},
	{SectionMembership, "Membership", "Members, loyalty tiers, hacker invites."},
	{SectionAccounts, "Accounts", "Admin accounts and their permissions."},
	{SectionAccounting, "Accounting", "Double-entry ledger: chart of accounts, journal, period close, financial reports."},
}

// sectionSet is the set of valid section keys, derived from the catalog.
var sectionSet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(catalog))
	for _, s := range catalog {
		m[s.Key] = struct{}{}
	}
	return m
}()

// Sections returns the ordered catalog of grantable sections (for the UI).
func Sections() []SectionInfo {
	out := make([]SectionInfo, len(catalog))
	copy(out, catalog)
	return out
}

// WorkshopSections is a new member's zone (the people screen's "workshop" with the shared sections
// every member has, and dictionaries): no shop, no money (analytics, accounting). A new invite and a
// join request approved by the link grant it; migration 0030 narrowed the open invites saved
// before it to the same list.
var WorkshopSections = []string{
	SectionTasks, SectionFiles, SectionContent,
	SectionModels, SectionFittings, SectionTechCards, SectionInventory,
	SectionProduction, SectionCosting,
	SectionDictionaries,
}

// ValidSection reports whether key is a known section.
func ValidSection(key string) bool {
	_, ok := sectionSet[key]
	return ok
}

// Requirement is the section + minimum access level a method needs.
//
// SuperOnly narrows it further: the method is callable by a super account and by NOBODY else — not
// by a scoped account holding Section at Access (or every section at write), and not by a legacy
// pre-RBAC token either, although a legacy token is full access everywhere else. Section and Access
// stay meaningful on a SuperOnly entry (they keep the classification test's invariants and say where
// the method would live if it were ever delegated); the flag is what gates.
//
// ConsoleOnly narrows a SuperOnly method to the operator console when teams mode is on: no team
// token opens it, not even a team #1 owner's super token or an operator's team entry — only an
// aud=console operator token, which the auth edge checks on a chain of its own (edge.go
// consoleAdminChain). rbac cannot tell the modes apart, so Allow still answers SuperOnly for these
// methods; the edge never asks it in teams mode. With teams mode off (one store, no console) the
// installation's super keeps them, as before.
type Requirement struct {
	Section string
	Access  entity.AccessLevel
	// Alt is a second section that also grants the method, at the SAME Access. Only the style facts,
	// size chart, economics and alert-threshold read carry it: the tech-card page reads and saves them,
	// so a tech_cards (or costing) member must not need products / analytics too (X7). altMethods in
	// rbac_test.go pins the set.
	Alt         string
	SuperOnly   bool
	ConsoleOnly bool
}

func rd(section string) Requirement { return Requirement{Section: section, Access: entity.AccessRead} }
func wr(section string) Requirement { return Requirement{Section: section, Access: entity.AccessWrite} }

// or adds the Alt section to a requirement (same access level).
func (r Requirement) or(alt string) Requirement { r.Alt = alt; return r }

// wrConsole is wr(section) that only the operator console may call in teams mode, and only a super
// account with teams mode off (see Requirement.ConsoleOnly).
func wrConsole(section string) Requirement {
	return Requirement{Section: section, Access: entity.AccessWrite, SuperOnly: true, ConsoleOnly: true}
}

// methodRequirements maps each mutating/reading admin method (bare method name,
// without the service prefix) to the section + access it requires. Every method
// of AdminService must appear here or in allowlist; a completeness test enforces
// that so a newly added RPC can never ship unprotected.
var methodRequirements = map[string]Requirement{
	// catalog colorways / variants
	"CreateColorway":       wr(SectionProducts),                      // R2/R4 write decomposition (was UpsertColorway)
	"UpdateColorway":       wr(SectionProducts),                      // R2/R4 write decomposition (was UpsertColorway)
	"UpdateColorwayRecipe": wr(SectionProducts),                      // colourway-owned material recipe (S2/S3 write-path)
	"UpdateStyle":          wr(SectionProducts).or(SectionTechCards), // R4: sole writer of catalogue-style facts
	"GetColorwaysPaged":    rd(SectionProducts),
	"GetColorwayByID":      rd(SectionProducts),
	"ArchiveColorwayByID":  wr(SectionProducts), // was DeleteColorwayByID (archive-not-delete, R6/R9)
	// Физическое удаление колорвея живёт в ТОМ ЖЕ скоупе, что и архивирование, и это выбор: обе
	// операции снимают колорвей с карточки, различаются только обратимостью, и разводить их по
	// правам значило бы завести роль, которая может архивировать, но не может стереть опечатку —
	// то есть ровно ту, для которой фича и написана. Необратимость охраняет не право и не сухой
	// прогон (dry_run никем не навязан — клиент вправе позвать сразу dry_run = false), а сам
	// предикат: удалить можно только то, что никогда не продавалось, не стояло в партии и в
	// настиле и не имеет остатка, и он пере-проверяется внутри транзакции удаления.
	"DeleteColorwayByID":       wr(SectionProducts),
	"PublishColorway":          wr(SectionProducts), // R6 lifecycle transition
	"TransitionColorwayStatus": wr(SectionProducts), // R6 lifecycle transition (hide/unhide/archive)
	"UpdateVariantStock":       wr(SectionProducts),
	"CreateVariant":            wr(SectionProducts), // R2 variant CRUD
	"UpdateVariant":            wr(SectionProducts), // R2 variant CRUD (status patch)
	"ArchiveVariant":           wr(SectionProducts), // R2 archive-not-delete
	"ListVariantSeconds":       rd(SectionProducts), // 0251 B-grade seconds read surface
	"SetVariantPrice":          wr(SectionProducts), // 0251 manual B-grade price (catalogue price, not costing)
	// Style size chart (R5). Preserves the pre-R5 authorization: the chart used to be edited through
	// the catalog product save (UpsertColorway = SectionProducts), so the same catalog role keeps it.
	"GetStyleSizeChart":               rd(SectionProducts).or(SectionTechCards),
	"UpdateStyleSizeChart":            wr(SectionProducts).or(SectionTechCards),
	"GetStyleCutList":                 rd(SectionProducts), // Q6: read-only production cut-list projection (mirror consumer)
	"RelinkDraftColorway":             wr(SectionProducts), // R4: move a draft colourway to another style
	"CloneStyleForSeason":             wr(SectionProducts), // R4: deep-clone a style under a new season
	"SyncColorwayCostFromOwningStyle": wr(SectionProducts),
	"ApplyColorwayPaletteToSlots":     wr(SectionProducts), // T45: the explicit «apply to slots» door — a recipe write
	"GetColorwayCustoms":              rd(SectionProducts),
	"SetColorwayCustoms":              wr(SectionProducts),
	"ListStockChangeHistory":          rd(SectionProducts),
	"ListStockChanges":                rd(SectionProducts),
	// the waitlist is a demand signal on products (Phase 9) — same read section as the catalog.
	"ListProductWaitlist": rd(SectionProducts),
	// controlled merch dictionaries (R9): colour / collection / tag + closed ISO country. Q5: curating
	// a dictionary is a right separate from editing the catalog that consumes it, so their dedicated
	// management RPCs live in SectionDictionaries (reads + writes), not products. Catalog pickers read
	// the flat dictionary via the allowlisted GetDictionary, so this does not touch catalog editing.
	"ListColors":        rd(SectionDictionaries),
	"CreateColor":       wr(SectionDictionaries),
	"UpdateColor":       wr(SectionDictionaries),
	"ArchiveColor":      wr(SectionDictionaries),
	"ListCollections":   rd(SectionDictionaries),
	"CreateCollection":  wr(SectionDictionaries),
	"UpdateCollection":  wr(SectionDictionaries),
	"ArchiveCollection": wr(SectionDictionaries),
	"ListTags":          rd(SectionDictionaries),
	"CreateTag":         wr(SectionDictionaries),
	"UpdateTag":         wr(SectionDictionaries),
	"ArchiveTag":        wr(SectionDictionaries),
	"CreateFiber":       wr(SectionDictionaries),
	"ArchiveFiber":      wr(SectionDictionaries),
	"ListCountries":     rd(SectionDictionaries),
	"SetCountryActive":  wr(SectionDictionaries),
	// care labels: fibre names on the label + animal_non_textile flag
	"UpsertFiberLabelTranslations": wr(SectionDictionaries),
	// promo
	"AddPromo":         wr(SectionPromo),
	"ListPromos":       rd(SectionPromo),
	"DeletePromoCode":  wr(SectionPromo),
	"DisablePromoCode": wr(SectionPromo),
	"UpdatePromoCode":  wr(SectionPromo),
	// orders
	"GetOrderByUUID":        rd(SectionOrders),
	"ListOrders":            rd(SectionOrders),
	"GetOrdersOverview":     rd(SectionOrders),
	"ListOrderComments":     rd(SectionOrders),
	"SetTrackingNumber":     wr(SectionOrders),
	"SetShipmentActualCost": wr(SectionOrders),
	"RefundOrder":           wr(SectionOrders),
	"DeliveredOrder":        wr(SectionOrders),
	"CancelOrder":           wr(SectionOrders),
	"AddOrderComment":       wr(SectionOrders),
	"CreateCustomOrder":     wr(SectionOrders),
	// analytics
	"GetMetrics":             rd(SectionAnalytics),
	"GetDashboard":           rd(SectionAnalytics),
	"GetStyleEconomics":      rd(SectionAnalytics).or(SectionCosting),
	"GetChannelRoasSettled":  rd(SectionAnalytics),
	"UpsertInventoryTargets": wr(SectionAnalytics),
	"UpsertChannelSpend":     wr(SectionAnalytics),
	// OPEX v2 detailed line/recurring APIs (NF-08). Classified under analytics like the legacy
	// aggregate; the handlers additionally gate on costing:* (writes → PermissionDenied, reads →
	// empty) because the figures are confidential cost data. SectionCosting itself is field-shaping
	// only and is never a method requirement, so it can't appear here.
	"UpsertOpexLines":      wr(SectionAnalytics),
	"DeleteOpexLine":       wr(SectionAnalytics),
	"ListOpexLines":        rd(SectionAnalytics),
	"UpsertOpexRecurring":  wr(SectionAnalytics),
	"ArchiveOpexRecurring": wr(SectionAnalytics),
	"ListOpexRecurring":    rd(SectionAnalytics),
	// Employee registry (gap-07 v2 A) — salary journal's people. Same analytics + costing:* gating
	// as recurring OPEX (the registry carries a default_monthly_cost, confidential cost data).
	"UpsertEmployee":      wr(SectionAnalytics),
	"ArchiveEmployee":     wr(SectionAnalytics),
	"ListEmployees":       rd(SectionAnalytics),
	"GetAlertSettings":    rd(SectionAnalytics).or(SectionTechCards),
	"UpsertAlertSettings": wr(SectionAnalytics),
	// VAT rates feed the tax engine (declarations/JPK), not business metrics — governed by
	// accounting for segregation of duties (D-5), so a metrics-only operator can't move tax numbers.
	"GetVatRates":    rd(SectionAccounting),
	"UpsertVatRates": wr(SectionAccounting),
	// content / media
	"UploadContentImage": wr(SectionContent),
	"UploadContentVideo": wr(SectionContent),
	"UploadPattern":      wr(SectionContent),
	// UploadContentVector — МЕДИА-глагол, и права у него РОВНО как у соседей по семейству: тот же
	// content:write, что кладёт картинку и видео на ту же полку. Не tech_cards — дверь ничья не
	// карточная: она только кладёт байты в медиа-хранилище, а привязку к карточке делает
	// ImportDesignVector под своим собственным правом. Границу «что за байты» держит не право, а
	// гейт формы в bucket.UploadContentNonRaster (svgcheck.InspectSVG).
	"UploadContentVector": wr(SectionContent),
	// UploadContentModel — ТОТ ЖЕ ДОВОД ДОСЛОВНО, и он повторён, а не заменён ссылкой, потому что
	// это второй член семейства, а не второе имя одного глагола: дверь кладёт .glb на ту же полку,
	// что картинка, видео и вектор, и карточки не касается вовсе — привязку делает
	// RegisterDesignUpload под правом tech_cards:write. Границу «что за байты» держит гейт формы в
	// bucket.UploadContentNonRaster (checkGLB), а не право.
	"UploadContentModel": wr(SectionContent),
	"DeleteFromBucket":   wr(SectionContent),
	// ReplaceMediaPicture rewrites a media row's picture in place (a rotated photo): the same
	// content:write as the upload it repeats and the delete it stands beside.
	"ReplaceMediaPicture": wr(SectionContent),
	"ListObjectsPaged":    rd(SectionContent),
	"ListMediaMonths":     rd(SectionContent),
	"ListMediaFacets":     rd(SectionContent),
	"GetMediaUsage":       rd(SectionContent),
	// hero
	"AddHero":                wr(SectionHero),
	"GetBackgroundHeroColor": rd(SectionHero),
	"SetBackgroundHeroColor": wr(SectionHero),
	// archive
	"AddArchive":        wr(SectionArchive),
	"UpdateArchive":     wr(SectionArchive),
	"DeleteArchiveById": wr(SectionArchive),
	"GetArchiveByID":    rd(SectionArchive),
	"GetArchivesPaged":  rd(SectionArchive),
	// email campaigns and saved audience predicates
	"UpsertEmailSegment": wr(SectionCampaigns),
	"GetEmailSegment":    rd(SectionCampaigns),
	"ListEmailSegments":  rd(SectionCampaigns),
	"DeleteEmailSegment": wr(SectionCampaigns),
	// wr, not rd: PreviewEmailSegment persists the cached audience count for a saved segment.
	"PreviewEmailSegment":        wr(SectionCampaigns),
	"UpsertEmailCampaign":        wr(SectionCampaigns),
	"GetEmailCampaign":           rd(SectionCampaigns),
	"ListEmailCampaignsPaged":    rd(SectionCampaigns),
	"DeleteEmailCampaign":        wr(SectionCampaigns),
	"RenderCampaignPreview":      rd(SectionCampaigns),
	"SendTestEmail":              wr(SectionCampaigns),
	"SendCampaignNow":            wr(SectionCampaigns),
	"AutoTranslateEmailCampaign": wr(SectionCampaigns),
	"ScheduleCampaign":           wr(SectionCampaigns),
	"PauseCampaign":              wr(SectionCampaigns),
	"ResumeCampaign":             wr(SectionCampaigns),
	"CancelCampaign":             wr(SectionCampaigns),
	"GetCampaignDispatchStatus":  rd(SectionCampaigns),
	"GetCampaignMetrics":         rd(SectionCampaigns),
	"GetCampaignRecipients":      rd(SectionCampaigns),
	// models
	"AddModel":              wr(SectionModels),
	"GetModel":              rd(SectionModels),
	"UpdateModel":           wr(SectionModels),
	"DeleteModel":           wr(SectionModels),
	"ListModels":            rd(SectionModels),
	"GetModelMannequinPose": rd(SectionModels),
	"PutModelMannequinPose": wr(SectionModels),
	// fittings
	"AddFitting":    wr(SectionFittings),
	"GetFitting":    rd(SectionFittings),
	"UpdateFitting": wr(SectionFittings),
	"DeleteFitting": wr(SectionFittings),
	"ListFittings":  rd(SectionFittings),
	// fitting change requests (S26): structured remark items with dedicated CRUD + carry-over
	"AddFittingChangeRequest":       wr(SectionFittings),
	"UpdateFittingChangeRequest":    wr(SectionFittings),
	"DeleteFittingChangeRequest":    wr(SectionFittings),
	"ListOpenFittingChangeRequests": rd(SectionFittings),
	"DraftFittingEdits":             wr(SectionFittings),
	// samples (new-flow NF-04) — part of the fitting/try-on cycle
	"AddSample":    wr(SectionFittings),
	"UpdateSample": wr(SectionFittings),
	"DeleteSample": wr(SectionFittings),
	"GetSample":    rd(SectionFittings),
	"ListSamples":  rd(SectionFittings),
	// sample substitutions (§2.7): dev-time material deviations on a sample
	"AddSampleSubstitution":    wr(SectionFittings),
	"DeleteSampleSubstitution": wr(SectionFittings),
	"ListSampleSubstitutions":  rd(SectionFittings),
	// tech cards
	"CreateTechCard":     wr(SectionTechCards),
	"SuggestStyleNumber": rd(SectionTechCards), // Q1: propose the next style number for a season
	// Q5 role assignments. The lightweight admin picker they were assigned from (ListAdmins) used to
	// live here on the argument "a role-assigner needs tech_cards, not accounts"; it has since grown
	// three more callers in sections that do not contain tech cards, so it moved to the allowlist —
	// see there for the full reasoning.
	"AssignTechCardRole":            wr(SectionTechCards),
	"RemoveTechCardRoleAssignment":  wr(SectionTechCards),
	"ExitTechCardGuide":             wr(SectionTechCards),
	"ListTechCardRoleAssignments":   rd(SectionTechCards),
	"GetTechCard":                   rd(SectionTechCards),
	"UpdateTechCard":                wr(SectionTechCards),
	"ListTechCardSnapshots":         rd(SectionTechCards),
	"RestoreTechCardSnapshot":       wr(SectionTechCards),
	"DeleteTechCardPatternRevision": wr(SectionTechCards),
	"DeleteTechCard":                wr(SectionTechCards),
	"ListTechCards":                 rd(SectionTechCards),
	"ListMyRecentTechCards":         rd(SectionTechCards),
	// Standalone editor projects are authoring artifacts: opening their editable payload and every
	// mutation use the same tech_cards:write grant as editing a card.
	"GetPatternProject":           wr(SectionTechCards),
	"ListPatternProjects":         wr(SectionTechCards),
	"ListPatternProjectRevisions": wr(SectionTechCards),
	"SavePatternProject":          wr(SectionTechCards),
	"AttachPatternProject":        wr(SectionTechCards),
	"DetachPatternProject":        wr(SectionTechCards),
	"DeletePatternProject":        wr(SectionTechCards),
	"GetStylePipeline":            rd(SectionTechCards),
	"GetTechCardReadiness":        rd(SectionTechCards),
	// CONSTRUCTION-аудит (машинный слой): rd, не wr, и это НЕ описка рядом с AI-методами этой
	// секции, которые стоят на записи. Те тратят деньги ключа — это авторинг. Этот только
	// пересчитывает уже сохранённую карточку и ничего не выводит, чего внимательный читатель той же
	// карточки не вывел бы сам. Повесить его на запись значило бы отнять аудит у роли, которая
	// карточки читает, но не правит, — то есть ровно у того, кому «что здесь не так» и нужно. Его
	// LLM-брат (волна 2) классифицируется wr отдельно.
	"GetTechCardConstructionAudit": rd(SectionTechCards),
	// Его LLM-брат и узкий файлинг находки — ЗАПИСЬ, и это правило для всякого AI-метода: платное
	// нажатие — авторинг. AnalyzeTechCardConstruction ничего не сохраняет, и «не пишет — значит
	// чтение» здесь неверно: нажатие ТРАТИТ ДЕНЬГИ ключа, а грант на трату — это грант авторинга, а
	// не чтения. Раздать его всем, кто карточки читает, значило бы раздать кнопку с ценой.
	"AnalyzeTechCardConstruction": wr(SectionTechCards),
	// EnhanceText (T15) — the `ai ✦` rewrite of a card's free-text field. Stores nothing, and is a
	// WRITE by the same precedent: a press spends the AI key, and rewriting a card's text is
	// authoring it. The route is /api/admin/ai/enhance-text, but the grant is the card's.
	"EnhanceText": wr(SectionTechCards),
	// SuggestPrompts (B-15) — the `Ideas ▾` door of a PLAYGROUND prompt field. Stores nothing and
	// is a WRITE by EnhanceText's precedent: a press spends the AI key (it draws the SAME 30/h
	// window as EnhanceText), and it may read the card's pictures.
	"SuggestPrompts": wr(SectionTechCards),
	// SuggestCallouts (T28) — the `suggest ✦` chip of the ARTIFACTS sheet. Stores nothing; a WRITE by
	// the same precedent (a press spends the AI key, the SAME 30/h window as EnhanceText).
	"SuggestCallouts": wr(SectionTechCards),
	// AddTechCardIssue пишет строку — тут спорить не о чем. Он работает и на ЗАМОРОЖЕННОЙ карточке
	// (issues вне CONSTRUCTION-дайджеста), но замороженность карточки — не права: право одно и то
	// же на всех состояниях, иначе роль зависела бы от стадии.
	"AddTechCardIssue":       wr(SectionTechCards),
	"SetTechCardFindingSeen": wr(SectionTechCards),
	// Каталог работ (виды операций, 0329/0330). Чтение — обычное чтение тех-карт: каталог не несёт
	// ни денег, ни персональных данных, а без него пикер работ пуст. Запись дефолта — ГЛОБАЛЬНАЯ
	// (пара «работа + поле» на все карточки), поэтому tech-card write, а не read: жест меняет то,
	// чем заполнится форма у всех остальных.
	"GetOperationWorkCatalog":      rd(SectionTechCards),
	"RememberOperationWorkDefault": wr(SectionTechCards),
	"GetCostingFxRates":            rd(SectionTechCards),
	"UpsertCostingFxRates":         wr(SectionTechCards),
	"CreateMaterial":               wr(SectionTechCards),
	"UpdateMaterial":               wr(SectionTechCards),
	"ArchiveMaterial":              wr(SectionTechCards),
	"GetMaterial":                  rd(SectionTechCards),
	"ListMaterials":                rd(SectionTechCards),
	"AddMaterialPrice":             wr(SectionTechCards),
	"ListMaterialPrices":           rd(SectionTechCards),
	// Phase 3: reprice rewrites BOM money → tech-card write PLUS costing:write (checked in-handler).
	"RepriceTechCardBom": wr(SectionTechCards),
	// Phase 2 migration exception report: read surface; amounts additionally need costing:read
	// (stripped in-handler otherwise, same rule as every cost figure).
	"ListCostingMigrationExceptions": rd(SectionTechCards),
	"ListTechCardReleases":           rd(SectionTechCards),
	"GetTechCardRelease":             rd(SectionTechCards),
	"AddTechCardDevExpense":          wr(SectionTechCards),
	"DeleteTechCardDevExpense":       wr(SectionTechCards),
	"ListTechCardDevExpenses":        rd(SectionTechCards),
	// style assembly bill: on-garment auxiliary components (labels/tags) — a PLM/style concern (WS7, §2.8)
	"UpsertStyleAssembly":  wr(SectionTechCards),
	"ListStyleAssembly":    rd(SectionTechCards),
	"GetStyleCostEstimate": rd(SectionTechCards),
	// colour variants of an auxiliary card's warehouse output (0252): tech-card content, edited by
	// whoever edits the card. Reads travel on GetTechCard/ListTechCards, so there is no read RPC.
	"UpsertTechCardOutputVariant": wr(SectionTechCards),
	"DeleteTechCardOutputVariant": wr(SectionTechCards),
	"SaveTechCardMarker":          wr(SectionTechCards),
	"GetTechCardMarker":           rd(SectionTechCards),
	"DeleteTechCardMarker":        wr(SectionTechCards),
	// Designating the НОРМИРОВОЧНАЯ раскладка (Ф3.4) — a decision about what the CARD says, under the
	// same right as the rest of the card's content. Deliberately NOT production:write, unlike the
	// workshop settings beside it: a припуск по умолчанию is a fact about the ЦЕХ and belongs to
	// whoever runs the floor, while a norm belongs to one card and is chosen by whoever keeps it. Not
	// a section of its own either — it writes a column of tech_card_marker, which this same right
	// already writes through SaveTechCardMarker.
	"SetTechCardMarkerNorm": wr(SectionTechCards),
	// ИНДЕКС РАЗМЕРОВ ВЫКРОЕК (Ф6.3) — tech-cards WRITE, and the asymmetry with
	// CheckProductionRunReadiness above is the point. This WRITES a derived fact about the card's
	// patterns, from the patterns tab, in the same session as the upload it describes. A production
	// planner must not be able to write it: the index feeds the readiness gate, so the right to
	// rewrite it is the right to clear one's own blocker.
	"PutTechCardPatternSizeIndex": wr(SectionTechCards),
	// Площади деталей кроя (Ф0): тот же уровень, что индекс размеров — производный факт о
	// выкройках карточки, пишется со вкладки выкроек, и им кормится костинг и гейт релиза.
	// Плановик производства не должен уметь его переписать: право переписать площади — это право
	// снять себе блокер.
	"SaveTechCardPieceAreas":            wr(SectionTechCards),
	"PutTechCardPatternSemanticSidecar": wr(SectionTechCards),
	"GetTechCardPatternSemanticSidecar": rd(SectionTechCards),
	"GetTechCardSavedAssemblySnapshot":  rd(SectionTechCards),
	// Подтверждённые швы (tech_card_seam): тот же уровень, что площади — решение технолога о
	// сборке из выкроек карточки, пишется с вкладки конструкции. Отдельные RPC, lock_version не
	// двигают и в дайджест не входят; выпущенная карточка отказывает.
	"UpsertTechCardSeams": wr(SectionTechCards),
	"DeleteTechCardSeams": wr(SectionTechCards),
	// Тот же жест шва одной записью (строки + связи с шагами под lock_version): то же право, что у
	// двух RPC выше, — новый клиент пишет швы только им.
	"ChangeTechCardSeams":       wr(SectionTechCards),
	"UpsertTechCardPieceFolds":  wr(SectionTechCards),
	"DeleteTechCardPieceFolds":  wr(SectionTechCards),
	"ReplaceTechCardPieceFolds": wr(SectionTechCards),
	"SetTechCardPieceCloth":     wr(SectionTechCards),
	// 3D-форма вещи (tech_card_cloth_form): кэш, посчитанный в браузере по выкройкам карточки.
	// Читать — право чтения карточки; сохранять — то же право, что у швов.
	"GetTechCardClothForm":  rd(SectionTechCards),
	"SaveTechCardClothForm": wr(SectionTechCards),
	// Журнал решений по догадкам швов (tech_card_seam_decision): пишется тем же жестом, что и шов,
	// поэтому то же право. Только дописывание; читать — через db.sh.
	"AddTechCardSeamDecisions": wr(SectionTechCards),
	// Seam hints (unit-seams line F): asking the model spends the key (write); reading the stored hint
	// is card reading; an override and the code dictionary are the owner's edits (write).
	"SuggestTechCardSeamHints":    wr(SectionTechCards),
	"GetTechCardSeamHints":        rd(SectionTechCards),
	"SetTechCardSeamHintOverride": wr(SectionTechCards),
	"ListPieceCodeDictionary":     rd(SectionTechCards),
	"SetPieceCodeDictionaryEntry": wr(SectionTechCards),
	// НАПРАВЛЕНИЕ ТКАНИ gap report (Ф1.8) — tech-cards READ, and specifically not production nor a
	// section of its own. Every field it returns is BOM-tab content the same account already reads
	// card by card through GetTechCard (line name, section, назначение, семпловая, approval state);
	// the report only reads it ACROSS cards. It carries no money, so the field-shaping SectionCosting
	// does not apply. The work it produces — filling направление in on the BOM tab — needs
	// tech_cards:write anyway, so a reader who can see the list and not act on it is the intended
	// asymmetry rather than a gap. Never allowlisted: allowlisted means ANY authenticated account may
	// call it, and this one enumerates the whole style portfolio by article and name.
	"ListTechCardFabricDirectionGaps": rd(SectionTechCards),

	// ПОЛОСА DESIGN — студийная половина тех-карты: прогоны генерации, их картинки, верстак и
	// векторные слои. Вся секция — tech_cards, и ни одного метода в allowlist: полоса перечисляет
	// портфель стилей картинками и тратит деньги ключа.
	//
	// СВОЕЙ СЕКЦИИ У НЕЁ НЕТ НАМЕРЕННО. Полоса рисует содержимое ОДНОЙ карточки — эскизы, виды,
	// выноски, — то есть ровно то, что tech_cards уже читает и пишет. Отдельное право означало бы
	// аккаунт, который правит карточку, но не видит, из чего она собрана.
	"GetDesignBand":  rd(SectionTechCards),
	"ListDesignRuns": rd(SectionTechCards),
	// The dry run of a run's inputs (101): reads the card, spends nothing.
	"PreviewDesignRunInputs": rd(SectionTechCards),
	// Чтение ОДНОГО прогона целиком — снимок входов, попытки, картинки. Право то же, что у ленты:
	// это та же карточка, взятая по одной строке, а не другой объём знания. Деньги здесь не
	// тратятся — реран платит через StartDesignRun, который стоит на записи.
	"GetDesignRun": rd(SectionTechCards),
	// Чтение ОДНОГО слоя со штрихами. Отдельный метод, потому что GetDesignBand отдаёт слои без
	// штрихов; право то же самое — это содержимое той же карточки, просто взятое поштучно.
	"GetDesignEditLayer": rd(SectionTechCards),
	// ВСЁ ПИШУЩЕЕ И ВСЁ ТРАТЯЩЕЕ — write, включая те методы, которые «просто прячут» или «просто
	// помечают». Прецедент рядом: AnalyzeTechCardConstruction и EnhanceText стоят на записи именно
	// потому, что тратят деньги ключа, а не потому, что сохраняют строку.
	//
	// StartDesignRun и DraftDesignIdea — платные вызовы: право их звать это право выставить
	// организации счёт, и на чтении им места нет ни при каких обстоятельствах.
	"StartDesignRun":  wr(SectionTechCards),
	"DraftDesignIdea": wr(SectionTechCards),
	// Moodboard quiz: generating spends the key (write); the answers are card data (write / read).
	"GenerateDesignQuiz":    wr(SectionTechCards),
	"SaveDesignQuizAnswers": wr(SectionTechCards),
	"GetDesignQuizAnswers":  rd(SectionTechCards),
	// Auto parts: naming a flat's parts spends the key (write).
	"SuggestDesignParts":     wr(SectionTechCards),
	"SuggestDesignPartsCard": wr(SectionTechCards),
	// Pattern import: naming an imported pattern's pieces spends the key (write).
	"SuggestPatternPieces": wr(SectionTechCards),
	// Pattern import: classifying an imported pattern's pages spends the key (write).
	"ClassifyPatternPages": wr(SectionTechCards),
	// Assembly skeleton: the AI second opinion on the order spends the key (write).
	"SuggestAssemblySkeleton": wr(SectionTechCards),
	// PARTS pieces list (M6): the designer's edit of card data (write; spends no key).
	"SetDesignPartsPieces": wr(SectionTechCards),
	// Flat route join list: generating spends the key, saving edits card data (write).
	"GenerateDesignJoins": wr(SectionTechCards),
	"SetDesignJoins":      wr(SectionTechCards),
	"CancelDesignRun":     wr(SectionTechCards),
	"ArchiveDesignRun":    wr(SectionTechCards),
	"HideDesignPicture":   wr(SectionTechCards),
	"UndoDesignEdit":      wr(SectionTechCards),
	"RedoDesignEdit":      wr(SectionTechCards),
	// «Удалить насовсем» (O-68, D-74) — та же запись о карточке, что «спрятать», только необратимая;
	// право то же: кто может прятать кроп, тот может его и стереть. Денег не тратит.
	"DeleteDesignPicture": wr(SectionTechCards),
	// «Выбран» — такое же дешёвое обратимое утверждение о картинке, как «спрятан»,
	// и права у них одни: кто может прятать, тот может и выбирать.
	"SetDesignPictureSelected": wr(SectionTechCards),
	"RegisterDesignUpload":     wr(SectionTechCards),
	"SplitDesignPicture":       wr(SectionTechCards),
	"SetDesignBenchSlot":       wr(SectionTechCards),
	"SetDesignDetailKept":      wr(SectionTechCards),
	"SetDesignReferenceRole":   wr(SectionTechCards),
	"SetDesignReferenceHeld":   wr(SectionTechCards), // 109: «remove from prompt» — the same record as the role
	// Полки ассетов карточки (0354): ткани, паттерны, фурнитура и их разметка на флэтах. Это
	// ЗАПИСЬ О КАРТОЧКЕ, а не деньги: ассет ничего не тратит, он объявляет, из чего сделано
	// изделие, — и потому стоит рядом с ролью референса, а не рядом со StartDesignRun.
	"UpsertDesignAsset":          wr(SectionTechCards),
	"DeleteDesignAsset":          wr(SectionTechCards),
	"SetDesignAssetColorway":     wr(SectionTechCards), // 0357: чья это ткань
	"SetDesignAssetBinding":      wr(SectionTechCards), // 0368: ткань пары (колорвей, слот)
	"SetDesignAssetPlacement":    wr(SectionTechCards),
	"DeleteDesignAssetPlacement": wr(SectionTechCards),
	"DeleteDesignDetailSlot":     wr(SectionTechCards),
	"SaveDesignEditLayer":        wr(SectionTechCards),
	"FlattenDesignEditLayer":     wr(SectionTechCards),
	// Цветовой план карточки (0364): покрашенные флэты и «какой цвет = какая ткань». Стоит рядом с
	// полками ассетов и по тому же доводу — это ЗАПИСЬ О КАРТОЧКЕ, объявление того, из чего сделано
	// изделие. Денег не тратит: карты рисуют и загружают до всякого прогона, а платит за них
	// StartDesignRun, у которого право своё.
	"SetDesignColourPlan": wr(SectionTechCards),
	// ImportDesignVector НИЧЕГО НЕ ТРАТИТ — он подшивает уже загруженный SVG, — но пишет слой и
	// заводит картинку с провенансом imported_svg. Право пишущее, потому что запись, а не потому
	// что деньги; машинная векторизация это StartDesignRun с kind=vector, у которого право уже есть.
	"ImportDesignVector": wr(SectionTechCards),
	// ЭКСПОРТ/ИМПОРТ ТЕХ-КАРТЫ ZIP-АРХИВОМ.
	//
	// ExportTechCardArchive — wr(tech_cards), и это НЕ описка рядом с GetTechCard. Экспорт не
	// «читает карточку»: он одним файлом уносит ЗА ПРЕДЕЛЫ панели приватные выкройки, паспорта
	// материалов и медиа. Осознанная выдача наружу — право того, кто карточку ведёт, а не всякого,
	// кому её дали посмотреть; повесить архив на чтение значило бы раздать вынос вместе с просмотром.
	// Денег в архиве нет по построению (money_policy манифеста), поэтому SectionCosting здесь не
	// участвует — иначе право на цены пришлось бы проверять ещё и тут.
	//
	// CommitTechCardImport — wr(tech_cards), хотя импорт пишет НЕ ТОЛЬКО в тех-карты: он заводит
	// строки медиатеки и кладёт файлы в бакет, то есть содержимое секции content. Второй секцией
	// его не гейтим — карта допускает ровно одну секцию на метод, и требование content:write
	// отняло бы импорт у технолога, который в медиатеку сам не ходит. Классификация идёт ЗА
	// СОДЕРЖИМЫМ ОТВЕТА и за смыслом жеста (прецедент — GetBomWastageSuggestion и
	// GetProductionRunMaterialPlan ниже: обе читают факты карточки, но классифицированы по тому,
	// чей это экран). Медиа тут — материал одной карточки, а не курирование библиотеки.
	//
	// Загрузка архива с сухим прогоном в этой карте отсутствует СОЗНАТЕЛЬНО: она HTTP-multipart
	// (POST /api/techcard-archive/upload), а карта гейтит только gRPC-методы. Тот маршрут проверяет
	// wr(tech_cards) руками, до чтения тела.
	"ExportTechCardArchive": wr(SectionTechCards),
	"CommitTechCardImport":  wr(SectionTechCards),
	// FileTechCardsIntoLibrary (0492) files every card's media and files into the library tree, the
	// same write every tech card save does for its own card; a dry run only reports.
	"FileTechCardsIntoLibrary": wr(SectionTechCards),
	// Отчёт импорта — обычное чтение тех-карты: он не несёт ни денег, ни чужих секций, а без него
	// баннер «импортировано» на карточке не объясним. Закрытие баннера — запись: жест снимает
	// предупреждение у ВСЕХ, кто откроет карточку, и берёт дыры импорта на себя.
	"GetTechCardImportReport":         rd(SectionTechCards),
	"AcknowledgeTechCardImportReport": wr(SectionTechCards),
	// КОЛОРВЕИ ИЗ АРХИВА — wr(PRODUCTS), а не wr(tech_cards), и это единственный метод фичи,
	// который уходит из её секции. Три предыдущих пишут карточку; этот СОЗДАЁТ ПРОДУКТЫ — той же
	// внутренней дорогой, что CreateColorway двумя сотнями строк выше, с тем же UNIQUE(style_id,
	// color_code) и тем же драфт-статусом. Классификация идёт за тем, что жест ЗАВОДИТ, а не за
	// тем, из какого экрана его нажимают: повесить создание колорвеев на tech_cards:write значило
	// бы раздать создание продуктов всякому, кто ведёт тех-карты, в обход всей секции products.
	//
	// Следствие, которое надо назвать вслух: технолог с tech_cards:write и без products:write
	// импортирует карточку и НЕ МОЖЕТ нажать эту кнопку. Это не пробел — это то же ограничение,
	// которое не даёт ему завести колорвей руками, и отчёт импорта остаётся у него на экране
	// целиком, просто с непримененными строками.
	//
	// Карта допускает ровно одну секцию на метод, поэтому tech_cards:write здесь НЕ требуется
	// вторым гейтом; неизменяемость карточки (релиз/заморозка) закрывает не право, а стор —
	// RequireMutableTechCard внутри создания колорвея.
	"ApplyTechCardImportColorways": wr(SectionProducts),
	// production runs (партии)
	"CreateProductionRun":  wr(SectionProduction),
	"UpdateProductionRun":  wr(SectionProduction),
	"DeleteProductionRun":  wr(SectionProduction),
	"GetProductionRun":     rd(SectionProduction),
	"ListProductionRuns":   rd(SectionProduction),
	"ReceiveProductionRun": wr(SectionProduction),
	// the atomic receipt command additionally requires products:write, enforced in-handler
	// (it moves sellable stock); the interceptor gate stays the production section.
	"PostProductionRunReceipt": wr(SectionProduction),
	// the reversal additionally requires products:write AND costing:write, enforced in-handler
	// (it moves sellable stock and rolls back cost_price).
	"ReverseProductionRunReceipt":  wr(SectionProduction),
	"GetProductionRunMaterialPlan": rd(SectionProduction),
	// КАТ-ЛИСТ ПАРТИИ — та же секция и то же READ, что у материального плана строкой выше: обе
	// проекции читают одни и те же факты карточки (BOM, колорвеи, рецепты) поверх одного и того же
	// прогона, и классифицировать сестёр по-разному значило бы завести аккаунт, который видит,
	// сколько ткани заказать, но не видит, что из неё выкроить.
	//
	// НЕ SectionCosting, и это проверяется содержимым, а не привычкой: в ответе нет ни одного
	// денежного поля, и по построению не может быть — он уходит на бумагу в цех и в публичный
	// манифест наряда, где стрипать костинг некому.
	"GetProductionRunCutPlan": rd(SectionProduction),
	// НАСТИЛЫ ПРОГОНА (Ф4). Секция production, и это не выбор по умолчанию: настил — план ЦЕХА
	// (сколько слоёв, каким маркером, с какой ткани), а не содержимое карточки. Тот же довод, что у
	// UpdateWorkshopSettings ниже — «менять это может тот, кто ведёт цех, а не всякий, кто правит
	// карточку». Чтение НЕ в allowlist: в ответе едут количества, артикулы и покрытие, то есть
	// содержимое производственного плана, а не справочник.
	//
	// SaveTechCardMarker выше остаётся wr(SectionTechCards): раскройный маркер сохраняется ТЕМ ЖЕ
	// RPC с production_run_id != 0, и дополнительное требование production:write проверяется в
	// обработчике — прецедент PostProductionRunReceipt / ReverseProductionRunReceipt, где карта
	// держит одну секцию, а вторая проверяется кодом. Второй RPC ради секции дал бы две реализации
	// одной валидации, которые разойдутся молча.
	"SaveProductionRunLay":   wr(SectionProduction),
	"DeleteProductionRunLay": wr(SectionProduction),
	"ListProductionRunLays":  rd(SectionProduction),
	// ПРИЁМКА КРОЯ (Ф5б.5) — та же секция и по тому же доводу: выкроенное и принятое в пошив считает
	// тот, кто ведёт цех. Чтение НЕ в allowlist — в ответе едут количества прогона.
	//
	// Заметим, что секция здесь НЕ следует из статуса прогона: приёмку кроя принимают и на закрытом
	// прогоне (это отчёт о прошлом, а не план), поэтому единственный, кто её ограничивает, — вот эта
	// карта.
	"SaveProductionRunCutReceipt":   wr(SectionProduction),
	"DeleteProductionRunCutReceipt": wr(SectionProduction),
	"ListProductionRunCutReceipts":  rd(SectionProduction),
	// КАЛИБРОВКА КОЭФФИЦИЕНТА РАСКРОЯ (Ф5б.3) — production READ, ХОТЯ ЖИВЁТ НА ЭКРАНЕ АРТИКУЛА.
	//
	// Секция следует за тем, ЧТО В ОТВЕТЕ, а не за тем, где кнопка. А в ответе — разбор по настилам:
	// id прогонов, id и названия карточек, замеренный расход цеха. Классифицируй мы это как
	// tech_cards (где живут остальные чтения материала), владелец каталога без доступа к производству
	// читал бы, сколько ткани ушло на каждую партию. Довод тот же, по которому ListProductionRunLays
	// выше не в allowlist. Следствие названо: клиент на экране артикула обязан пережить
	// PermissionDenied, показав отсутствие предложения, а не ошибку.
	//
	// READ, и это не формальность: сервер здесь НИЧЕГО НЕ ПИШЕТ — коэффициент принимает рука
	// владельца артикула через UpdateMaterial, у которого своя (tech_cards:write) проверка.
	"GetMaterialCuttingCoefficientSuggestion": rd(SectionProduction),
	// ПРЕДЛОЖЕНИЕ ПРОЦЕНТА РАСКРОЯ (T7 волна 2) — та же классификация и ДОСЛОВНО тот же довод, что у
	// соседа строкой выше: ответ несёт разбор по настилам (id прогонов, карточки, замеренный расход
	// цеха), поэтому production:read, а не tech_cards — и READ, потому что сервер ничего не пишет:
	// процент принимает рука через UpdateTechCard со своей (tech_cards:write) проверкой. Забыть RPC
	// в этой карте — не «открыть», а ЗАКРЫТЬ его всем, кроме суперпользователя: неизвестный метод
	// запрещается fail-closed, и на бете под суперпользователем это незаметно.
	"GetBomWastageSuggestion": rd(SectionProduction),
	// ГЕЙТ ГОТОВНОСТИ ПРОГОНА (Ф6) — production READ, and specifically NOT tech_cards.
	//
	// The argument, not the taste: this RPC has ONE consumer (the run-creation modal) and ONE
	// meaning («why can I not create this run»). Whoever is entitled to create a run —
	// CreateProductionRun is wr(production) — must be entitled to read the reason it was refused;
	// otherwise a planner without tech-card access gets a refusal and NO WAY to learn its cause,
	// which is a dead control stating an unfixable requirement. The precedent is immediate:
	// GetProductionRunMaterialPlan above reads the very same card facts (BOM, colourways, recipes)
	// and is classified the same way. The answer carries no money, so SectionCosting does not apply.
	"CheckProductionRunReadiness": rd(SectionProduction),
	// «Дом настроек цеха» (Ф2.5) — the physical shop floor's constants (cutting table length today;
	// припуск, высота стопки, минимальный зазор next). Classified under production, NOT under
	// SectionSettings: that section is the STOREFRONT's configuration ("Store settings and shipment
	// carriers"), and the precedent for domain config is GetAlertSettings/UpsertAlertSettings, which
	// sit in the section they serve rather than in settings.
	//
	// The write gate is deliberately production:write and not tech_cards:write. Changing the table
	// length moves the verdict for every раскладка in the shop, so it belongs to whoever runs the
	// floor, not to everyone who may edit a card.
	//
	// The READ is not here — it is allowlisted, see the allowlist below for why a single section
	// gate could not serve both of its readers.
	"UpdateWorkshopSettings": wr(SectionProduction),
	// material warehouse (new-flow NF-01)
	"ReceiveMaterialStock":      wr(SectionInventory),
	"ReceiveMaterialStockBatch": wr(SectionInventory),
	"IssueMaterialStock":        wr(SectionInventory),
	"AdjustMaterialStock":       wr(SectionInventory),
	"BatchIssueMaterialStock":   wr(SectionInventory),
	"GetMaterialStock":          rd(SectionInventory),
	"ListMaterialStock":         rd(SectionInventory),
	"ListMaterialMovements":     rd(SectionInventory),
	"ConvertMaterialStock":      wr(SectionInventory),
	"ShrinkMaterialLot":         wr(SectionInventory),
	"GetMaterialConversion":     rd(SectionInventory),
	// packaging BOM consumed on ship (gap-07 v2 B) — warehouse config
	"UpsertPackagingBom": wr(SectionInventory),
	"ListPackagingBom":   rd(SectionInventory),
	// packaging recipe per product/style + global fallback (PLM rework §2.8, Q3)
	"UpsertPackagingRecipe": wr(SectionInventory),
	"ListPackagingRecipe":   rd(SectionInventory),
	// structured lots / rolls (gap-07 v2 D)
	"ListMaterialLots": rd(SectionInventory),
	// tasks (internal team kanban)
	"AddTask":             wr(SectionTasks),
	"GetTask":             rd(SectionTasks),
	"GetTaskIdByTicker":   rd(SectionTasks),
	"SubmitTaskReview":    wr(SectionTasks),
	"ListTaskReviews":     rd(SectionTasks),
	"GetTaskFileContent":  rd(SectionTasks),
	"SaveTaskFileContent": wr(SectionTasks),
	"UpdateTask":          wr(SectionTasks),
	"MoveTask":            wr(SectionTasks),
	"DeleteTask":          wr(SectionTasks),
	"AddTaskComment":      wr(SectionTasks),
	"ListTaskComments":    rd(SectionTasks),
	// Description history (0504): read under the same guard as the task's comments.
	"ListTaskDescriptionVersions": rd(SectionTasks),
	"GetTaskDescriptionVersion":   rd(SectionTasks),
	// @-mentions (0505): the caller's own list and own read state, so reading is enough for both.
	"ListMyMentions": rd(SectionTasks),
	"ReadMyMentions": rd(SectionTasks),
	"ListTaskEvents": rd(SectionTasks),
	"ListMyInbox":    rd(SectionTasks),
	"ReadMyInbox":    rd(SectionTasks),
	"ListTasks":      rd(SectionTasks),
	// Custom boards (0420): the rail is read with the board, edited under the same write right.
	"ListTaskBoards":    rd(SectionTasks),
	"AddTaskBoard":      wr(SectionTasks),
	"ReorderTaskBoards": wr(SectionTasks),
	"UpdateTaskBoard":   wr(SectionTasks),
	"DeleteTaskBoard":   wr(SectionTasks),

	// files library
	"GetLibraryFile":         rd(SectionFiles),
	"GetLibraryFileContent":  rd(SectionFiles),
	"SaveLibraryFileContent": wr(SectionFiles),
	"ListLibraryFiles":       rd(SectionFiles),
	"UpdateLibraryFile":      wr(SectionFiles),
	"DeleteLibraryFile":      wr(SectionFiles),
	"ListFileTopics":         rd(SectionFiles),
	"CreateFileTopic":        wr(SectionFiles),
	"RenameFileTopic":        wr(SectionFiles),
	"DeleteFileTopic":        wr(SectionFiles),
	// Merge edits the topic vocabulary, assign labels files: same section as
	// rename/delete, and both write.
	"MergeFileTopics":         wr(SectionFiles),
	"AssignLibraryFileTopics": wr(SectionFiles),
	// ГРУППИРОВКА: ТИП ТЕМЫ И СЛОВАРЬ РОЛЕЙ. Та же секция files и никакой новой: это та же
	// библиотека, разложенная иначе, а не второй раздел. Чтение словаря — files:read (роли не
	// секрет от того, кто видит сетку; счётчики при этом персональны, как у тем), правки словаря
	// и простановка роли — files:write.
	//
	// SetLibraryFileRoles — ЗАПИСЬ ПОД ПРЕДИКАТОМ: files:write здесь необходим, но проверку
	// видимости каждого файла делает стор, и один невидимый id отказывает всей пачке. Второго
	// гейта в хендлере (как у владельцев и доступа) тут нет намеренно — роль не расширяет ничей
	// доступ, она только раскладывает уже видимое.
	"UpdateFileTopicMeta": wr(SectionFiles),
	"ListFileRoles":       rd(SectionFiles),
	"UpsertFileRole":      wr(SectionFiles),
	"MergeFileRoles":      wr(SectionFiles),
	"SetLibraryFileRoles": wr(SectionFiles),
	// ПРОЕКТ ↔ СТИЛЬ (0321): «каким файлом сделана эта вещь». Та же секция files и никакой новой
	// — библиотека, посмотренная с другой стороны.
	//
	// ListStyleFileProjects ЧИТАЕТСЯ С КАРТОЧКИ ВЕЩИ, НО ТРЕБУЕТ files:read, А НЕ techcards:read,
	// и это осознанно: ответ несёт ИМЕНА проектов и ЧИСЛА файлов, то есть содержимое библиотеки.
	// Повесить его на секцию тех-карт значило бы сделать карточку вещи боковым каналом, через
	// который человек без прав на файлы читает, как называются проекты и сколько в них лежит.
	// Человек без files:read просто не получает этот блок — клиент прячет его на PermissionDenied.
	//
	// Обратное плечо симметрично и его здесь НЕТ намеренно: список стилей проекта отдаёт номера и
	// имена тех-карт обладателю files:read. Это принято — артикул и имя стиля в этой системе не
	// секрет (их печатает половина экранов), а требовать ОБЕ секции значило бы закрыть страницу
	// проекта от того самого человека, который её и наполняет.
	"LinkFileTopicStyle":    wr(SectionFiles),
	"UnlinkFileTopicStyle":  wr(SectionFiles),
	"ListFileTopicStyles":   rd(SectionFiles),
	"ListStyleFileProjects": rd(SectionFiles),
	// files:write is NECESSARY here but not SUFFICIENT: the handler additionally requires the caller
	// to be the uploader, a current owner, or a super-admin. Without that second gate any files:write
	// account could appoint itself owner of anybody's file — and once the access levels land, appoint
	// itself INTO a file it was not allowed to see. Precedent for "the map holds one section, the code
	// checks the rest": PostProductionRunReceipt / ReverseProductionRunReceipt.
	"SetLibraryFileOwners": wr(SectionFiles),
	// ОБСУЖДЕНИЕ ФАЙЛА. Чтение ленты — files:read, письмо в ленту — files:write, и асимметрия названа:
	// обсуждение классифицировано как СОДЕРЖИМОЕ библиотеки, а не как её просмотр, поэтому files:read
	// ленту читает, но не пополняет. Второй гейт — править и удалять можно ТОЛЬКО свою реплику, супер
	// любую — стоит в хендлере: карта держит одну секцию, тот же приём, что у SetLibraryFileOwners.
	"ListLibraryFileComments":  rd(SectionFiles),
	"AddLibraryFileComment":    wr(SectionFiles),
	"UpdateLibraryFileComment": wr(SectionFiles),
	"DeleteLibraryFileComment": wr(SectionFiles),
	// ДОСТУП К ФАЙЛУ: уровень (team|people|link), поимённый список, публичная ссылка и журнал.
	//
	// Чтения — files:read: уровень и список не секрет от того, кто сам файл уже видит, а невидимый файл
	// до этих RPC не доходит — предикат видимости отвечает NotFound раньше. Витрина «что у нас открыто»
	// ходит под тем же предикатом, поэтому её выдача у разных людей разная; это принято планом и
	// написано на самом экране.
	//
	// Записи — files:write И круг «загрузивший|владелец|супер» в хендлере, ровно как у владельцев: без
	// второго гейта любой files:write выкладывает чужой файл в интернет одним запросом. Публичный
	// маршрут GET|HEAD /api/f/{token} в этой карте отсутствует по построению — он не RPC и ходит без
	// JWT, как /api/p|pv|rp.
	"GetLibraryFileAccess":   rd(SectionFiles),
	"ListSharedLibraryFiles": rd(SectionFiles),
	"SetLibraryFileAccess":   wr(SectionFiles),
	"RotateLibraryFileLink":  wr(SectionFiles),
	// MARKDOWN-ЗАМЕТКИ. Заметка — обычный файл библиотеки, поэтому и права у неё файловые: чтение текста
	// files:read, создание и сохранение files:write. Своей секции нет сознательно — она дала бы аккаунт,
	// который читает заметку, но не файл, в котором она лежит.
	"CreateLibraryNote":      wr(SectionFiles),
	"GetLibraryNoteContent":  rd(SectionFiles),
	"SaveLibraryNoteContent": wr(SectionFiles),
	"ListNoteContentSaves":   rd(SectionFiles),
	// AI-ФОРМАТИРОВАНИЕ ТЕКСТА ЗАМЕТКИ — files:WRITE, хотя сервер не сохраняет ни байта: то же
	// правило, что у EnhanceText и AnalyzeTechCardConstruction, где AI-авторинг классифицирован как
	// запись. Довод не формальный: метод существует, чтобы породить содержимое, которое человек примет
	// в буфер и сохранит, и читатель библиотеки не должен уметь запустить авторинг. Заодно это
	// единственный тормоз расхода на модель — платный вызов не должен быть доступен всякому, у кого
	// есть files:read.
	// task archive + checklist
	"ArchiveTask":              wr(SectionTasks),
	"UnarchiveTask":            wr(SectionTasks),
	"AddTaskChecklistItem":     wr(SectionTasks),
	"SetTaskChecklistItemDone": wr(SectionTasks),
	"DeleteTaskChecklistItem":  wr(SectionTasks),
	// Сабтаски, связи и удаление реплики. Все четыре — ЗАПИСЬ по секции задач; у DeleteTaskComment
	// поверх этого стоит ВТОРОЙ гейт в хендлере («свою реплику — автор, супер — любую»), потому что
	// карта прав знает секцию, но не знает, чья это реплика.
	"SetTaskParent":     wr(SectionTasks),
	"SetTaskFolders":    wr(SectionTasks),
	"AddTaskLink":       wr(SectionTasks),
	"DeleteTaskLink":    wr(SectionTasks),
	"DeleteTaskComment": wr(SectionTasks),
	// Шаблоны задач (0512): список — чтение, сохранение/удаление/создание из шаблона — запись.
	"ListTaskTemplates":      rd(SectionTasks),
	"SaveTaskTemplate":       wr(SectionTasks),
	"DeleteTaskTemplate":     wr(SectionTasks),
	"CreateTaskFromTemplate": wr(SectionTasks),
	// ЗАДАЧИ ФАЙЛА — секция TASKS, а не files, хотя все три RPC живут по адресу /api/admin/files/… и
	// зовутся с карточки файла. Секция следует за тем, ЧТО В ОТВЕТЕ, а не за тем, где кнопка (прецедент
	// GetMaterialCuttingCoefficientSuggestion выше в production): в ответе едут заголовки, колонки,
	// исполнители и сроки задач, а мутация пишет строку принадлежности ЗАДАЧИ — task_file каскадит от
	// задачи, не от файла. Классифицируй мы это как files, аккаунт с одной библиотекой читал бы доску
	// боком, поимённо.
	//
	// Следствие названо, чтобы его не приняли за баг: на карточке файла человек без tasks:read получает
	// PermissionDenied, и блок задач обязан пережить его надписью «нет доступа к задачам», а не
	// сломанной карточкой.
	"ListLibraryFileTasks":      rd(SectionTasks),
	"AttachLibraryFileToTask":   wr(SectionTasks),
	"DetachLibraryFileFromTask": wr(SectionTasks),
	// fulfillment board (orders projection: annotations + ship/deliver)
	"GetFulfillmentBoard":             rd(SectionFulfillment),
	"GetFulfillmentCard":              rd(SectionFulfillment),
	"SetFulfillmentAssignee":          wr(SectionFulfillment),
	"SetFulfillmentNotes":             wr(SectionFulfillment),
	"AddFulfillmentChecklistItem":     wr(SectionFulfillment),
	"SetFulfillmentChecklistItemDone": wr(SectionFulfillment),
	"DeleteFulfillmentChecklistItem":  wr(SectionFulfillment),
	"ShipFulfillmentOrder":            wr(SectionFulfillment),
	"MarkFulfillmentDelivered":        wr(SectionFulfillment),
	"PrepareShippingLabel":            rd(SectionFulfillment),
	"GenerateShippingLabel":           wr(SectionFulfillment),
	"GetShippingOptions":              rd(SectionFulfillment),
	"VoidShippingLabel":               wr(SectionFulfillment),
	"SchedulePickup":                  wr(SectionFulfillment),
	// packer/QC packing spec: order → items + assembly + packaging (read-only projection, WS7 scope 3)
	"GetOrderPackingSpec": rd(SectionFulfillment),
	// settings
	"UpdateSettings":          wr(SectionSettings),
	"UpsertPaymentMethodFees": wr(SectionSettings),
	"AddShipmentCarrier":      wr(SectionSettings),
	"UpdateShipmentCarrier":   wr(SectionSettings),
	"DeleteShipmentCarrier":   wr(SectionSettings),
	// AI PROVIDERS PANEL — SUPER ONLY, reads included (owner decision D-03, ai-providers plan A8).
	// These RPCs hand out and rotate the keys that spend the company's money at nine providers, move
	// every AI feature between them, and show what each person spent. There is deliberately NO
	// section for them: a grantable "ai" section would make key custody delegable, and the owner
	// said it is not. They sit in SectionSettings only so the entry stays a valid Requirement;
	// settings:write does NOT open them — SuperOnly is checked in Authorize before anything else.
	//
	// A legacy pre-RBAC token is refused here too, although it passes everywhere else: "full access"
	// on such a token means "minted before permissions existed", not "is a super admin", and the
	// panel's whole point is that exactly the supers hold the keys.
	//
	// CONSOLE ONLY in teams mode (accounts-flow lane G, owner: «AI PROVIDERS должен быть только у
	// суперадмина лекало студио»): the keys and routes are the installation's, not a team's, so no
	// team sign-in opens them — not team #1's owners, not an operator who entered a team. Only an
	// operator signed in to the console does (auth edge, consoleAdminChain).
	"GetAiProvidersConfig": wrConsole(SectionSettings),
	"UpdateAiProvider":     wrConsole(SectionSettings),
	"SetAiProviderKey":     wrConsole(SectionSettings),
	"SetAiDefaults":        wrConsole(SectionSettings),
	"SetAiRoute":           wrConsole(SectionSettings),
	"GetAiSpendReport":     wrConsole(SectionSettings),
	// support
	"GetSupportTicketById":         rd(SectionSupport),
	"GetSupportTicketByCaseNumber": rd(SectionSupport),
	"GetSupportTicketsPaged":       rd(SectionSupport),
	"UpdateSupportTicketStatus":    wr(SectionSupport),
	"UpdateSupportTicket":          wr(SectionSupport),
	"GetOrderReviewsPaged":         rd(SectionSupport),
	"DeleteOrderReview":            wr(SectionSupport),
	"GetProductReviewsPaged":       rd(SectionSupport),
	// membership
	"ListMembers":          rd(SectionMembership),
	"GetMember":            rd(SectionMembership),
	"OverrideTier":         wr(SectionMembership),
	"SetMemberStatus":      wr(SectionMembership),
	"SoftDeleteMember":     wr(SectionMembership),
	"HardEraseMember":      wr(SectionMembership),
	"GetTierHistory":       rd(SectionMembership),
	"SendMemberEmail":      wr(SectionMembership),
	"GetTierConfig":        rd(SectionMembership),
	"UpdateTierConfig":     wr(SectionMembership),
	"GenerateHackerInvite": wr(SectionMembership),
	"ListHackerInvites":    rd(SectionMembership),
	"RevokeHackerInvite":   wr(SectionMembership),
	"ListHackerAccounts":   rd(SectionMembership),
	"RevokeHackerStatus":   wr(SectionMembership),
	"GetTierAuditLog":      rd(SectionMembership),
	"RunTierBackfill":      wr(SectionMembership),
	// accounts (management RPCs)
	"ListAccounts":             rd(SectionAccounts),
	"CreateAccount":            wr(SectionAccounts),
	"UpdateAccountPermissions": wr(SectionAccounts),
	"SetAccountDisabled":       wr(SectionAccounts),
	"DeleteAccount":            wr(SectionAccounts),
	"ResetAccountPassword":     wr(SectionAccounts),
	// team members (multi-tenant): people and invites of the calling team (ListTeamMembers is on the
	// allowlist: every member opens the workspace screen)
	"InviteTeamMember":            wr(SectionAccounts),
	"SetTeamInviteAccess":         wr(SectionAccounts),
	"RevokeTeamInvite":            wr(SectionAccounts),
	"ResendTeamInvite":            wr(SectionAccounts),
	"GetTeamJoinLink":             wr(SectionAccounts),
	"RotateTeamJoinLink":          wr(SectionAccounts),
	"SetTeamJoinLinkEnabled":      wr(SectionAccounts),
	"ApproveTeamJoinRequest":      wr(SectionAccounts),
	"DeclineTeamJoinRequest":      wr(SectionAccounts),
	"RemoveTeamMember":            wr(SectionAccounts),
	"SetTeamMemberRole":           wr(SectionAccounts),
	"SendTeamMemberPasswordReset": wr(SectionAccounts),
	"SetTeamMemberPassword":       wr(SectionAccounts),
	// workspace screen: the team's brand data and a member's section rights (owner-only writes)
	"SetTeamBrand":        wr(SectionAccounts),
	"SetTeamMemberAccess": wr(SectionAccounts),
	// shop screen (lane X18): the calling team's shop, domains, payments and mail. Owner-only writes
	// (wr(SectionAccounts) + the handler's owner rule), as the workspace screen.
	"SetShopEnabled":      wr(SectionAccounts),
	"AttachShopDomain":    wr(SectionAccounts),
	"CheckShopDomain":     wr(SectionAccounts),
	"RemoveShopDomain":    wr(SectionAccounts),
	"SetShopPrimaryHost":  wr(SectionAccounts),
	"SetShopMail":         wr(SectionAccounts),
	"StartStripeConnect":  wr(SectionAccounts),
	"FinishStripeConnect": wr(SectionAccounts),
	"SetStripeKeys":       wr(SectionAccounts),
	"DisconnectStripe":    wr(SectionAccounts),
	// УДАЛЕНИЕ ПОЗИЦИИ СЛОВАРЯ СПЕЦИАЛЬНОСТЕЙ — ЗДЕСЬ, А НЕ В allowlist РЯДОМ С ЗАПИСЬЮ.
	// SetAccountSpecialties внизу разрешён всем аутентифицированным, потому что человек правит СВОЁ
	// самоописание, и новое имя только добавляется: ни у кого на экране ничего не пропадает.
	// Удаление — ровно наоборот. Словарь общий, он едет в каждом ответе пикера людей, и снятая
	// позиция исчезает у ВСЕХ, кто мог бы её выбрать. Это действие над чужими аккаунтами, а не над
	// своей подписью, поэтому послабление Р1 сюда не переносится: нужен accounts:write, то же право,
	// которым уже закрыта правка чужих специальностей.
	"DeleteAccountSpecialty": wr(SectionAccounts),
	// accounting (double-entry ledger, docs/plan-accounting/05-admin-api.md): chart of accounts,
	// journal (incl. manual entries + reversal), period close/reopen and the financial reports.
	"ListAcctAccounts":    rd(SectionAccounting),
	"CreateAcctAccount":   wr(SectionAccounting),
	"UpdateAcctAccount":   wr(SectionAccounting),
	"ArchiveAcctAccount":  wr(SectionAccounting),
	"CreateJournalEntry":  wr(SectionAccounting),
	"ReverseJournalEntry": wr(SectionAccounting),
	"ListJournalEntries":  rd(SectionAccounting),
	"GetJournalEntry":     rd(SectionAccounting),
	"ListAcctPeriods":     rd(SectionAccounting),
	"CloseAcctPeriod":     wr(SectionAccounting),
	"ReopenAcctPeriod":    wr(SectionAccounting),
	// posting-worker event review queue (H-1/H-2/B-5): listing is read, reprocess/resolve mutate state.
	"ListAcctEventsNeedingReview": rd(SectionAccounting),
	"ReprocessAcctEvent":          wr(SectionAccounting),
	"ResolveAcctEvent":            wr(SectionAccounting),
	"GetTrialBalance":             rd(SectionAccounting),
	"GetProfitLossStatement":      rd(SectionAccounting),
	"GetBalanceSheet":             rd(SectionAccounting),
	"GetAccountLedger":            rd(SectionAccounting),
	"GetAcctReconciliation":       rd(SectionAccounting),
	"GetVatReturnPL":              rd(SectionAccounting),
	"GetOssReturn":                rd(SectionAccounting),
	"ExportJpkV7M":                rd(SectionAccounting),
	"ExportOssReturn":             rd(SectionAccounting),
	"GetUkVatReturn":              rd(SectionAccounting),
	"GetFrs105Accounts":           rd(SectionAccounting),
	"GetCashFlowStatement":        rd(SectionAccounting),
	"GetFinancialHealth":          rd(SectionAccounting),

	// Wave 4 — money side: Revolut bank inbox (4.1) + AP/AR subledgers (4.4).
	"ImportBankCsv":  wr(SectionAccounting),
	"ListBankTxns":   rd(SectionAccounting),
	"PostBankTxn":    wr(SectionAccounting),
	"IgnoreBankTxn":  wr(SectionAccounting),
	"ListBankRules":  rd(SectionAccounting),
	"CreateBankRule": wr(SectionAccounting),
	"DeleteBankRule": wr(SectionAccounting),
	"CreateSupplier": wr(SectionAccounting),
	"ListSuppliers":  rd(SectionAccounting),
	"GetPayables":    rd(SectionAccounting),
	"GetReceivables": rd(SectionAccounting),
	"GetAcctAlerts":  rd(SectionAccounting),
	"GetVatUe":       rd(SectionAccounting),
	// Fixed-asset depreciation + corporation-tax accrual (#71).
	"CreateFixedAsset":     wr(SectionAccounting),
	"ListFixedAssets":      rd(SectionAccounting),
	"PostDepreciation":     wr(SectionAccounting),
	"AccrueCorporationTax": wr(SectionAccounting),
	// LIBRARY (media-files): turning a private file into a media row writes media, so content:write
	// gates it here; the handler also requires files:read and EnsureVisible on the file, and
	// feature.methodOverrides requires both the Media and the Files feature.
	"CopyLibraryFileToMedia": wr(SectionContent),
}

// allowlist is the set of admin methods any authenticated account may call
// regardless of its section grants. These are panel-wide reads that every screen
// needs (the dictionary) or an account's view of its own identity/permissions.
// Each entry carries its access class: a suspended (read-only) team may call the
// read ones only (Access).
var allowlist = map[string]entity.AccessLevel{
	"GetDictionary": entity.AccessRead,
	// Already-used values: the right follows the RECORDS that hold them, per group, so no single
	// section can gate the method — the handler (apisrv/admin used_values.go) decides: colourway
	// colours need products, material colours tech_cards (read to list, write to rename), and it fails
	// closed. The write class keeps a suspended (read-only) team out of the rename.
	"ListUsedValues":      entity.AccessRead,
	"RenameUsedValue":     entity.AccessWrite,
	"GetCurrentAccount":   entity.AccessRead,
	"ListAccountSections": entity.AccessRead,
	// Настройки цеха are shop-wide reference data — how long the cutting table is, and later the
	// default seam allowance, the stack-height limit and the minimum gap. They are read from TWO
	// sections that do not contain one another: the tech-card nesting modal (tech_cards) and the
	// настилы editor on the production run (production). methodRequirements allows exactly one
	// section per method, so ANY single read gate silently breaks one of the two callers — and it
	// breaks it as "the length is not configured", which is indistinguishable from the truthful
	// unset state and would make the screen quietly stop offering a default.
	//
	// Allowlisting the READ is the honest resolution: this is panel-wide configuration in the same
	// sense as the dictionary, and a table's length is not confidential. The WRITE stays gated on
	// production:write above — reading the shop's настройка and changing it for everyone are
	// different rights.
	"GetWorkshopSettings": entity.AccessRead,
	// ПИКЕР ЛЮДЕЙ. Moved here from rd(SectionTechCards), with the GetWorkshopSettings argument above
	// applied word for word: a picker of people is needed from at least three sections that do not
	// contain one another (files: owners and, later, access; tasks: the assignee; tech cards: the Q5
	// roles), methodRequirements allows exactly ONE section per method, and any single section
	// silently breaks the picker on the other screens — as an EMPTY list of people, which reads like
	// "there is nobody to pick" rather than like a refusal.
	//
	// Allowlisting is safe because of WHAT IS IN THE ANSWER, checked rather than assumed: id,
	// username, self-declared specialties and the is_super flag. That is the panel's staff directory,
	// not confidential material — and specifically not the shape that got ListTechCardFabricDirectionGaps
	// REFUSED an allowlist, which enumerates the whole style portfolio by article and name. Nothing
	// here says what anybody may DO: permissions travel on ListAccounts, which stays rd(accounts).
	// is_super is in the answer on purpose: the "no access to this section" screen names who grants it.
	"ListAdmins": entity.AccessRead,
	// СВОЮ СПЕЦИАЛЬНОСТЬ ЧЕЛОВЕК ПРАВИТ САМ, поэтому запись здесь, а не в wr(SectionAccounts) — и это
	// не послабление, а единственное место, где проверка вообще может стоять: интерсептор отрезал бы
	// self-edit ДО хендлера, и «одна строка на свой аккаунт» не выполнилась бы никогда. Чужой
	// username хендлер требует закрыть правом accounts:write (accountsWriteAccess).
	//
	// Довод: специальность не несёт ни грамма прав — это самоописание, которым ищут человека в
	// пикере. Поле, которое нельзя заполнить без администратора аккаунтов, остаётся пустым, а пустой
	// словарь специальностей обесценивает и пикер владельцев, и поиск людей, ради которых он заведён.
	// Цена ошибки — человек напишет себе неверную специальность и его хуже найдут; данных это не
	// трогает, прав не даёт, правится чужой рукой с accounts:write.
	//
	// Послабление кончается на записи: УДАЛЕНИЕ позиции общего словаря
	// (DeleteAccountSpecialty) стоит в methodRequirements как wr(SectionAccounts) — см. довод там.
	"SetAccountSpecialties": entity.AccessWrite,
	// TranslateFields (teams V2) — the ✦ translate button of the shared translation fields, used by
	// the product, hero, archive and email editors: four sections that do not contain one another, and
	// methodRequirements allows one section per method (the GetWorkshopSettings argument). It stores
	// nothing; what it can do is spend the AI key, so it is WRITE class (a suspended team cannot) and
	// the feature gate asks for `ai`. The per-admin hourly window in the handler bounds the spend.
	"TranslateFields": entity.AccessWrite,
	// TranscribeVoice (lekalo L) — the mic of the task description and of library notes: two
	// sections (tasks, files), one section per method, so like TranslateFields it is allowlisted as
	// WRITE class. It stores nothing; what it spends is the AI key — feature gate `ai`, a per-admin
	// hourly window and a concurrency cap in the handler.
	"TranscribeVoice": entity.AccessWrite,
	// ListTeamMembers (teams W) — the workspace screen's people block: every member of a team opens
	// it and sees the team's people, their roles and section rights (W spec Q3, default (a): members
	// see each other's sections). Moved here from rd(SectionAccounts), which a team member is never
	// granted, so the screen was refused to all but owners. The answer is the calling team's own people (the edge
	// resolves the team; no request field picks one): emails, roles, grants — nothing a member could
	// use to act, every change stays owner-only (wr(SectionAccounts) + the handler's owner rule).
	// Teams mode OFF keeps the old gate inside the handler — a legacy token, a super or accounts
	// read, else the edge's exact refusal text — so prod answers byte for byte as before.
	"ListTeamMembers": entity.AccessRead,
	// LeaveTeam (accounts-flow P) — the profile's `leave`: every member ends their own membership of
	// the calling team (no request field names a team or a person). The last working owner is
	// refused in the store. Write class, so a read-only team's member is refused at the edge.
	"LeaveTeam": entity.AccessWrite,
	// GetTeamStorage (lane X11) — the settings row «used / cap» of the calling team: every member reads
	// it (the edge resolves the team; nothing to act on). The cap changes only in the console.
	"GetTeamStorage": entity.AccessRead,
	// GetShop (lane X18) — the shop screen of the calling team: every member reads it; no keys or
	// Stripe account id are in it. Every change is owner-only (see the shop block above).
	"GetShop": entity.AccessRead,
	// LIBRARY (media-files). The unified list spans two sections that do not contain one another
	// (media = content, files = files) and methodRequirements allows one section per method, so the
	// edge lets any account in and the handler gates each branch: a branch the caller has neither the
	// section nor the team feature for is dropped; neither branch = PermissionDenied library_no_section.
	// Folder edits need content:write (Media on) OR files:write (Files on); moving an item needs write
	// in its own source's section. The writes are classed write so a read-only team is refused at the
	// edge even though Move/Rename names match no mutating prefix.
	"ListLibraryItems":           entity.AccessRead,
	"GetLibraryFacets":           entity.AccessRead,
	"ListLibraryFolders":         entity.AccessRead,
	"CreateLibraryFolder":        entity.AccessWrite,
	"RenameLibraryFolder":        entity.AccessWrite,
	"MoveLibraryFolder":          entity.AccessWrite,
	"DeleteLibraryFolder":        entity.AccessWrite,
	"SetLibraryFolderLabels":     entity.AccessWrite,
	"LabelLibraryItems":          entity.AccessWrite,
	"CreateLibraryFolderZipLink": entity.AccessRead,
	"MoveLibraryItems":           entity.AccessWrite,
	// Folder share link (0495): read the level / link with library read, change it with folder write
	// (the handler gates: requireFolderWrite plus the folder's creator or full access).
	"GetLibraryFolderAccess":  entity.AccessRead,
	"SetLibraryFolderAccess":  entity.AccessWrite,
	"RotateLibraryFolderLink": entity.AccessWrite,
}

// EncodePermissions formats a permission set as the "section:access" strings
// embedded in a JWT's perms claim (e.g. "orders:write"). Unknown-section or
// invalid-access entries are skipped so a malformed grant can't widen access.
func EncodePermissions(perms []entity.AdminPermission) []string {
	out := make([]string, 0, len(perms))
	for _, p := range perms {
		if !ValidSection(p.Section) || !p.Access.Valid() {
			continue
		}
		out = append(out, p.Section+":"+string(p.Access))
	}
	return out
}

// ParsePermissions decodes "section:access" claim strings into a section→access
// map. Malformed, unknown-section, or invalid-access entries are dropped (fail
// closed: a grant we can't understand confers nothing).
func ParsePermissions(perms []string) map[string]entity.AccessLevel {
	m := make(map[string]entity.AccessLevel, len(perms))
	for _, p := range perms {
		section, access, ok := strings.Cut(p, ":")
		if !ok || !ValidSection(section) {
			continue
		}
		lvl := entity.AccessLevel(access)
		if !lvl.Valid() {
			continue
		}
		// If a section appears twice, keep the stronger grant.
		if existing, ok := m[section]; ok && existing.Covers(lvl) {
			continue
		}
		m[section] = lvl
	}
	return m
}

// Allow reports whether an account with the given super flag and parsed
// permission map may call fullMethod. A SuperOnly method is allowed for a super
// account and for nobody else. Otherwise super accounts are allowed everything;
// allowlisted methods are allowed for anyone authenticated; unmapped methods are
// denied (fail closed). A token without the super claim carries no access beyond
// its perms: the pre-RBAC "no claim = full access" rule is gone (teams §3).
func Allow(fullMethod string, super bool, perms map[string]entity.AccessLevel) bool {
	req, allowlisted, known := Lookup(fullMethod)
	if known && req.SuperOnly {
		return super
	}
	if allowlisted || super {
		return true
	}
	if !known {
		return false
	}
	if have, ok := perms[req.Section]; ok && have.Covers(req.Access) {
		return true
	}
	if req.Alt == "" {
		return false
	}
	have, ok := perms[req.Alt]
	return ok && have.Covers(req.Access)
}

// AllowPreRBAC is the rule for a token minted before the super / perms claims existed, kept for
// teams mode OFF only (such tokens live for weeks, so a rollout must not break open panels): every
// method except the SuperOnly ones. Teams mode never calls it: there a token without claims gets Allow.
func AllowPreRBAC(fullMethod string) bool {
	req, _, known := Lookup(fullMethod)
	return !known || !req.SuperOnly
}

// ConsoleOnly reports whether fullMethod is an AdminService method that, in teams mode, only the
// operator console may call (Requirement.ConsoleOnly). An unmapped method is not: it fails closed
// on the team chain anyway.
func ConsoleOnly(fullMethod string) bool {
	req, _, known := Lookup(fullMethod)
	return known && req.ConsoleOnly
}

// Authorize is Allow with the old signature. The legacy flag is IGNORED: a token
// without the super claim is never full access any more (teams §3).
//
// Deprecated: use Allow.
func Authorize(fullMethod string, _ bool, super bool, perms map[string]entity.AccessLevel) bool {
	return Allow(fullMethod, super, perms)
}

// readsOnWriteGrant lists the methods that only read, yet are opened by a WRITE grant. Who may look
// is a permission decision (a pattern project's editable payload is for people who may edit tech
// cards); whether the call changes anything is a different question, and it is the one a suspended
// team asks. These pass on a read-only team; the grant a person needs stays exactly as it was.
// A method belongs here only when its handler and its store calls write nothing at all.
var readsOnWriteGrant = map[string]struct{}{
	"GetPatternProject":           {},
	"ListPatternProjects":         {},
	"ListPatternProjectRevisions": {},
}

// ReadsOnly reports whether an admin method changes nothing: its access class is read, or it is one
// of readsOnWriteGrant. The auth edge asks it for a suspended (read-only) team. An unmapped method
// and a SuperOnly one answer false: callers fail closed.
func ReadsOnly(fullMethod string) bool {
	lvl, ok := Access(fullMethod)
	if !ok {
		return false
	}
	if lvl == entity.AccessRead {
		return true
	}
	name := fullMethod[len(MethodPrefix):]
	if _, listed := readsOnWriteGrant[name]; !listed {
		return false
	}
	req, known := methodRequirements[name]
	return known && !req.SuperOnly
}

// Access returns the access class of an admin method: the level of its
// methodRequirements entry, or the explicit class of an allowlisted method. A
// SuperOnly method reports write (it is never callable on a read-only team).
// ok=false for an unmapped method; callers fail closed.
func Access(fullMethod string) (entity.AccessLevel, bool) {
	if len(fullMethod) <= len(MethodPrefix) || fullMethod[:len(MethodPrefix)] != MethodPrefix {
		return "", false
	}
	name := fullMethod[len(MethodPrefix):]
	if lvl, ok := allowlist[name]; ok {
		return lvl, lvl.Valid()
	}
	req, ok := methodRequirements[name]
	if !ok || !req.Access.Valid() {
		return "", false
	}
	if req.SuperOnly {
		return entity.AccessWrite, true
	}
	return req.Access, true
}

// Lookup resolves a gRPC full method to its access requirement.
//
//   - allowlisted=true  → any authenticated account may call it.
//   - known=true        → req holds the required section + access.
//   - known=false and allowlisted=false → the method is not mapped; callers must
//     fail closed (deny) rather than allow an unmapped admin method.
func Lookup(fullMethod string) (req Requirement, allowlisted, known bool) {
	if len(fullMethod) <= len(MethodPrefix) || fullMethod[:len(MethodPrefix)] != MethodPrefix {
		return Requirement{}, false, false
	}
	name := fullMethod[len(MethodPrefix):]
	if _, ok := allowlist[name]; ok {
		return Requirement{}, true, false
	}
	req, ok := methodRequirements[name]
	return req, false, ok
}
