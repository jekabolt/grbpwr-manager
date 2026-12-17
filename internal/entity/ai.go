package entity

import (
	"errors"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// ───────────────────────── AI providers (0373 config, 0374 ledger) ─────────────────────────
//
// Every vocabulary below is a VARCHAR in the database and is closed HERE, not by an ENUM or a CHECK
// (the design band rule, IsDesignRunKind): a new provider or purpose is one Go line and one seed row,
// never an ALTER on a live table.

// Provider keys — ai_provider.provider_key.
const (
	AIProviderOpenAI     = "openai"
	AIProviderAnthropic  = "anthropic"
	AIProviderGoogle     = "google"
	AIProviderOpenRouter = "openrouter"
	AIProviderApibost    = "apibost"
	AIProviderFal        = "fal"
	AIProviderRunblob    = "runblob"
)

// AIProviderKeys — every provider, in the panel's fixed order. A copy on every call.
func AIProviderKeys() []string {
	return []string{
		AIProviderOpenAI, AIProviderAnthropic, AIProviderGoogle, AIProviderOpenRouter,
		AIProviderApibost, AIProviderFal, AIProviderRunblob,
	}
}

// IsAIProviderKey reports whether v names a known provider.
func IsAIProviderKey(v string) bool {
	switch v {
	case AIProviderOpenAI, AIProviderAnthropic, AIProviderGoogle, AIProviderOpenRouter,
		AIProviderApibost, AIProviderFal, AIProviderRunblob:
		return true
	}
	return false
}

// Capabilities — what a provider can serve; also ai_model.kind.
const (
	AICapabilityChat   = "chat"
	AICapabilityImage  = "image"
	AICapabilityCutout = "cutout"
	AICapabilityEdit   = "edit"
	AICapabilityThreed = "threed"
	AICapabilityVideo  = "video"
)

// AICapabilities — every capability, in a fixed order. A copy on every call.
func AICapabilities() []string {
	return []string{
		AICapabilityChat, AICapabilityImage, AICapabilityCutout, AICapabilityEdit,
		AICapabilityThreed, AICapabilityVideo,
	}
}

// IsAICapability reports whether v names a known capability.
func IsAICapability(v string) bool {
	switch v {
	case AICapabilityChat, AICapabilityImage, AICapabilityCutout, AICapabilityEdit,
		AICapabilityThreed, AICapabilityVideo:
		return true
	}
	return false
}

// AIProviderCapabilities — what one provider can serve; nil for an unknown key. A copy on every call.
//
// This is what a route may ASK of a provider, not what is wired today: every chat provider has a
// transport since commit E (openai/apibost through oaichat, anthropic, google through gemini), runblob
// draws image.generate through its image transport since B-31 and serves the video purpose since B-32
// (the playground's video tile; D-05 superseded 28.09), and a provider without a key is refused by the
// registry as keyless/disabled rather than by this table.
func AIProviderCapabilities(key string) []string {
	switch key {
	case AIProviderOpenAI, AIProviderGoogle, AIProviderOpenRouter, AIProviderApibost:
		return []string{AICapabilityChat, AICapabilityImage}
	case AIProviderAnthropic:
		return []string{AICapabilityChat}
	case AIProviderFal:
		return []string{AICapabilityImage, AICapabilityCutout, AICapabilityEdit, AICapabilityThreed}
	case AIProviderRunblob:
		// image first: it is the capability with a purpose today (image.generate, B-31); video is what
		// the adapter was built for and what G2's purpose routes.
		return []string{AICapabilityImage, AICapabilityVideo}
	}
	return nil
}

// AIProviderServes reports whether provider key can serve capability.
func AIProviderServes(key, capability string) bool {
	for _, c := range AIProviderCapabilities(key) {
		if c == capability {
			return true
		}
	}
	return false
}

// Purposes — ai_route.purpose and ai_usage_event.purpose; 02-PLAN §4.1 less
// chat.techcard_operations_draft, retired with its button (O-66; migration 0378 deletes its seeded
// route row), plus video.generate — the purpose the owner named on 28.09 («в runblob есть и видео и
// фото — делай и то и то»; B-32, seeded by 0384 → runblob): a short clip from one picture of a card.
const (
	AIPurposeTechCardEnhance  = "chat.techcard_enhance"
	AIPurposeTechCardAnalysis = "chat.techcard_analysis"
	AIPurposeNoteMarkdown     = "chat.note_markdown"
	// AIPurposeVoiceMarkdown — voice input (the mic in a task description or a note, 0506): one
	// audio+JSON call returning the raw transcript and the same words as markdown.
	AIPurposeVoiceMarkdown  = "chat.voice_markdown"
	AIPurposeEmailTranslate = "chat.email_translate"
	// AIPurposeTechPackTranslate — the tech pack's translation for the factory (TranslateFields with
	// TRANSLATE_CONTEXT_TECHPACK; teams-guard lane 3, migration 0496 seeds its route from the email
	// translation's): its spend is booked as tech-pack translation, never as email translation.
	AIPurposeTechPackTranslate = "chat.techpack_translate"
	// AIPurposeShopTranslate — the auto-translate of shop copy (TranslateFields without a context:
	// product, collection, page fields; lekalo M, 0507 seeds its route from the email translation's).
	// Before it, shop copy borrowed chat.email_translate and its route.
	AIPurposeShopTranslate = "chat.shop_translate"
	// AIPurposeFittingEdits — a fitting note turned into change-request drafts (DraftFittingEdits;
	// lekalo M, 0507 seeds its route from the tech card ✦'s). Before it, it borrowed
	// chat.techcard_enhance and its route.
	AIPurposeFittingEdits    = "chat.fitting_edits"
	AIPurposeDesignDraftIdea = "chat.design_draft_idea"
	// AIPurposeDesignQuiz — the moodboard quiz (0389): one vision+JSON call asking the designer about
	// what is still unclear on the garment.
	AIPurposeDesignQuiz = "chat.design_quiz"
	// AIPurposeDesignParts — auto parts (0390): one vision+JSON call grouping the numbered regions of
	// a side's flat into named garment parts.
	AIPurposeDesignParts = "chat.design_parts"
	// AIPurposeCalloutSuggest — callout suggestions on the ARTIFACTS sheet (T28): one vision+JSON call
	// placing the callouts the card's own data implies onto its flats.
	AIPurposeCalloutSuggest = "chat.callout_suggest"
	// AIPurposeDesignJoins — the flat route's join list (0397): one vision+JSON call writing the
	// garment's construction on the fixed landmark ruler from its reference photos.
	AIPurposeDesignJoins = "chat.design_joins"
	// AIPurposePatternPieces — pattern import (F9, 0408): one vision+JSON call naming the numbered
	// pieces of an imported sewing pattern (code, name, fabrics, cut quantity, fold, pair).
	AIPurposePatternPieces = "chat.pattern_pieces"
	// AIPurposePatternPages — pattern import (A9): one vision+JSON call saying what each page of an
	// imported pattern file is (pattern tile, whole sheet, overview, instructions, cutting layout …).
	AIPurposePatternPages = "chat.pattern_pages"
	// AIPurposeAssemblySkeleton — the assembly skeleton's second opinion (lane E, 0409): one JSON
	// call reading the skeleton the client built off the pattern and suggesting an order, a reading
	// per ambiguous join and plausibility warnings. Shown marked AI, applied only on a press.
	AIPurposeAssemblySkeleton = "chat.assembly_skeleton"
	// AIPurposeTechCardSeams — seam hints (unit-seams line F, 0441): one vision+JSON call per tech
	// card input (cached by digest) giving a role per piece and a joins map per join step. A hint the
	// client shows and the owner fixes; it never writes a seam.
	AIPurposeTechCardSeams = "chat.techcard_seams"
	// AIPurposeBoardLabel / AIPurposeBoardRead — the moodboard labels (101-MOODBOARD-ROLES): a cheap
	// vision call names the view of a target picture (and proposes the purpose of a picture without
	// one); a strong one takes the unclear views and reads which detail a detail photo shows.
	AIPurposeBoardLabel      = "chat.board_label"
	AIPurposeBoardRead       = "chat.board_read"
	AIPurposePlaygroundIdeas = "chat.playground_ideas"
	AIPurposeImageGenerate   = "image.generate"
	AIPurposeImageCutout     = "image.cutout"
	AIPurposeImageExtend     = "image.extend"
	AIPurposeImageInpaint    = "image.inpaint"
	AIPurposeThreed          = "threed"
	AIPurposeVideoGenerate   = "video.generate"
)

// AIPurposes — every purpose, in the panel's fixed order. A copy on every call.
func AIPurposes() []string {
	return []string{
		AIPurposeTechCardEnhance, AIPurposeTechCardAnalysis,
		AIPurposeNoteMarkdown, AIPurposeVoiceMarkdown, AIPurposeEmailTranslate, AIPurposeShopTranslate, AIPurposeTechPackTranslate, AIPurposeFittingEdits, AIPurposeDesignDraftIdea, AIPurposeDesignQuiz, AIPurposeDesignParts, AIPurposeCalloutSuggest, AIPurposeDesignJoins, AIPurposePatternPieces, AIPurposePatternPages, AIPurposeAssemblySkeleton, AIPurposeTechCardSeams,
		AIPurposeBoardLabel, AIPurposeBoardRead,
		AIPurposePlaygroundIdeas, AIPurposeImageGenerate, AIPurposeImageCutout, AIPurposeImageExtend, AIPurposeImageInpaint,
		AIPurposeThreed, AIPurposeVideoGenerate,
	}
}

// IsAIPurpose reports whether v names a known purpose.
func IsAIPurpose(v string) bool {
	return AIPurposeCapability(v) != ""
}

// AIPurposeCapability — the capability a purpose needs; "" for an unknown purpose.
func AIPurposeCapability(p string) string {
	switch p {
	case AIPurposeTechCardEnhance, AIPurposeTechCardAnalysis,
		AIPurposeNoteMarkdown, AIPurposeVoiceMarkdown, AIPurposeEmailTranslate, AIPurposeShopTranslate, AIPurposeTechPackTranslate, AIPurposeFittingEdits, AIPurposeDesignDraftIdea, AIPurposeDesignQuiz, AIPurposeDesignParts, AIPurposeCalloutSuggest, AIPurposeDesignJoins, AIPurposePatternPieces, AIPurposePatternPages, AIPurposeAssemblySkeleton, AIPurposeTechCardSeams,
		AIPurposeBoardLabel, AIPurposeBoardRead,
		AIPurposePlaygroundIdeas:
		return AICapabilityChat
	case AIPurposeImageGenerate:
		return AICapabilityImage
	case AIPurposeImageCutout:
		return AICapabilityCutout
	case AIPurposeImageExtend, AIPurposeImageInpaint:
		return AICapabilityEdit
	case AIPurposeThreed:
		return AICapabilityThreed
	case AIPurposeVideoGenerate:
		return AICapabilityVideo
	}
	return ""
}

// AIPurposeOfRunKind — the purpose a design run of this kind spends under; "" for an unknown kind.
//
// Every run kind is named explicitly and there is no default: a new run kind that nobody mapped must
// come out as "" (and fail the coverage test) rather than be booked, plausibly and wrongly, as an
// image generation.
func AIPurposeOfRunKind(kind string) string {
	switch kind {
	case DesignRunKindFlat, DesignRunKindRender, DesignRunKindRecolor, DesignRunKindPattern,
		DesignRunKindFreeform:
		return AIPurposeImageGenerate
	case DesignRunKindCutout:
		return AIPurposeImageCutout
	case DesignRunKindExtend:
		return AIPurposeImageExtend
	case DesignRunKindInpaint:
		return AIPurposeImageInpaint
	case DesignRunKindThreed:
		return AIPurposeThreed
	case DesignRunKindVideo:
		return AIPurposeVideoGenerate
	case DesignRunKindDraftIdea:
		return AIPurposeDesignDraftIdea
	}
	return ""
}

// AIKeyKind names one of a provider's two key slots.
type AIKeyKind string

const (
	// AIKeyAPI is the key that serves generations.
	AIKeyAPI AIKeyKind = "api"
	// AIKeyAdmin is the reconciliation key for the provider's cost API (D-06); it never serves a
	// generation.
	AIKeyAdmin AIKeyKind = "admin"
)

// Ledger statuses — ai_usage_event.status (02-PLAN A1).
const (
	// AICallDispatching — the row exists, the request may be in flight. The ONLY status a row is born
	// with; FinishCall moves it on, the sweeper turns a stale one into AICallUnknown.
	AICallDispatching = "dispatching"
	// AICallOK — delivered.
	AICallOK = "ok"
	// AICallFree — failed before the request was written (not engaged): no money moved, cost 0.
	AICallFree = "free"
	// AICallFailed — failed after it was written, no charge reported.
	AICallFailed = "failed"
	// AICallChargedFailed — failed, and the provider reported a charge.
	AICallChargedFailed = "charged_failed"
	// AICallAccepted — an async submit was accepted; the collect that delivers prices this row.
	AICallAccepted = "accepted"
	// AICallUnknown — the outcome is not known (swept, or an engaged timeout): money may have moved.
	AICallUnknown = "unknown"
)

// AIUnpricedCallCeilingUSD is the temporary liability a capped team carries for each paid call whose
// real cost is not known yet. It covers both calls in flight and finished/accepted calls whose provider
// supplied no price; a real cost replaces the liability as soon as it is written to the ledger.
const AIUnpricedCallCeilingUSD = "0.25"

// AICallErrorSweeper is the error_code the sweeper writes on a stale dispatching row.
const AICallErrorSweeper = "sweeper"

// AICallStatuses — every ledger status. A copy on every call.
func AICallStatuses() []string {
	return []string{
		AICallDispatching, AICallOK, AICallFree, AICallFailed, AICallChargedFailed,
		AICallAccepted, AICallUnknown,
	}
}

// IsAICallStatus reports whether v names a known ledger status.
func IsAICallStatus(v string) bool {
	switch v {
	case AICallDispatching, AICallOK, AICallFree, AICallFailed, AICallChargedFailed,
		AICallAccepted, AICallUnknown:
		return true
	}
	return false
}

// Cost sources — ai_usage_event.cost_source: where the row's number came from, in rank order.
const (
	AICostProvider = "provider" // the provider reported USD for this call
	AICostUnits    = "units"    // billable units or credits × our tariff
	AICostTable    = "table"    // tokens × the code price table (price_version names it)
	AICostEstimate = "estimate" // draft-idea's booked estimate
	AICostFree     = "free"     // an AICallFree row: nothing was sent, nothing is owed
	AICostNone     = "none"     // no number: cost_usd stays NULL
)

// AICostSources — every cost source. A copy on every call.
func AICostSources() []string {
	return []string{AICostProvider, AICostUnits, AICostTable, AICostEstimate, AICostFree, AICostNone}
}

// IsAICostSource reports whether v names a known cost source.
func IsAICostSource(v string) bool {
	switch v {
	case AICostProvider, AICostUnits, AICostTable, AICostEstimate, AICostFree, AICostNone:
		return true
	}
	return false
}

// ErrAIVersionConflict — a config write named a config_version that is no longer current: somebody
// else saved first, and the page must reload instead of overwriting what it never saw.
var ErrAIVersionConflict = errors.New("ai config version conflict")

// ───────────────────────── config rows ─────────────────────────

// AIProvider is one ai_provider row. The *KeyEnc fields are CIPHERTEXT (nonce + AES-256-GCM under
// AI_KEYS_MASTER_KEY); only the registry opens them. nil = no key stored (the env key answers).
type AIProvider struct {
	Key               string     `db:"provider_key"`
	Label             string     `db:"label"`
	Enabled           bool       `db:"enabled"`
	APIKeyEnc         []byte     `db:"api_key_enc"`
	APIKeyLast4       string     `db:"api_key_last4"`
	APIKeyUpdatedAt   *time.Time `db:"api_key_updated_at"`
	APIKeyUpdatedBy   string     `db:"api_key_updated_by"`
	AdminKeyEnc       []byte     `db:"admin_key_enc"`
	AdminKeyLast4     string     `db:"admin_key_last4"`
	AdminKeyUpdatedAt *time.Time `db:"admin_key_updated_at"`
	AdminKeyUpdatedBy string     `db:"admin_key_updated_by"`
	UpdatedBy         string     `db:"updated_by"`
	UpdatedAt         time.Time  `db:"updated_at"`
}

// AIModel is one ai_model row: a custom slug somebody typed into a route. The curated catalogue is
// code (aiprov/pricing), not rows.
type AIModel struct {
	ProviderKey string `db:"provider_key"`
	Model       string `db:"model"`
	Label       string `db:"label"`
	Kind        string `db:"kind"` // a capability
	Disabled    bool   `db:"disabled"`
}

// AIRouteCandidate is one ai_route row of a purpose.
type AIRouteCandidate struct {
	Position    int    `db:"position"`
	ProviderKey string `db:"provider_key"` // "" = the capability's default provider
	Model       string `db:"model"`        // "" = the client's own default
}

// AIRoute is a purpose and its candidates, ordered by Position (1 = primary).
type AIRoute struct {
	Purpose    string
	Candidates []AIRouteCandidate
}

// AISettings is the ai_settings singleton.
type AISettings struct {
	ConfigVersion           uint64    `db:"config_version"`
	DefaultChatProviderKey  string    `db:"default_chat_provider_key"`
	DefaultImageProviderKey string    `db:"default_image_provider_key"`
	UpdatedBy               string    `db:"updated_by"`
	UpdatedAt               time.Time `db:"updated_at"`
}

// DefaultProviderFor is the provider a route candidate's "" names for capability under these
// settings: the stored default chat / image provider, openrouter when it is blank, and "" for a
// capability that has no default. It is the registry's rule (registry snapshot.defaultProvider); the
// store resolves a route's slugs with it and the panel compares a route's two candidates with it.
func (s AISettings) DefaultProviderFor(capability string) string {
	var k string
	switch capability {
	case AICapabilityChat:
		k = s.DefaultChatProviderKey
	case AICapabilityImage:
		k = s.DefaultImageProviderKey
	default:
		return ""
	}
	if k = strings.TrimSpace(k); k != "" {
		return k
	}
	return AIProviderOpenRouter
}

// AIConfig is the whole configuration the registry snapshots, as of Settings.ConfigVersion.
type AIConfig struct {
	Providers      []AIProvider
	Models         []AIModel
	Routes         []AIRoute
	Settings       AISettings
	BudgetTimezone string // from design_settings: the zone day_local is computed in
}

// AIProviderPatch — a partial provider write; nil = keep.
type AIProviderPatch struct {
	Enabled *bool
}

// AIDefaultsPatch — a partial write of the two default providers; nil = keep.
//
// ApplyToRoutes (28.09, SetAiDefaultsRequest.apply_to_routes): every purpose of a capability whose
// default this patch names is re-pointed at it in the same write — its primary becomes the "default"
// candidate; a fallback that would then be the primary itself is dropped (store/ai followDefault).
type AIDefaultsPatch struct {
	ChatProviderKey, ImageProviderKey *string
	ApplyToRoutes                     bool
}

// ───────────────────────── ledger rows ─────────────────────────

// Ledger actors that are not an admin login — ai_usage_event.actor when nobody asked. They are
// RESERVED: the ledger INSERT never looks them up in admins (the two words are spelled again in
// store/ai insertAICall, where a Go const cannot reach; its shape test pins them to these), and
// CreateAccount refuses them as a username. Without both, an account named "system" would take the
// id of every background call and show it as that person's spend.
const (
	// AIActorSystem — a call nobody pressed a button for: a background worker, a sweeper, a boot probe.
	AIActorSystem = "system"
	// AIActorUnknown — a call whose context carries no actor: a wiring defect, not a person.
	AIActorUnknown = "unknown"
)

// OperatorActor is the actor name of an operator-entry session (a console operator inside a team
// they are not a member of): the team's writes in such a session carry it. RESERVED like the
// ledger's pseudo-actors: an account with this name would take the operator's writes as its own.
const OperatorActor = "lekalo"

// AIActorIsReserved reports whether name is reserved — one of the ledger's pseudo-actors or the
// operator-entry actor — compared the way a username is stored (trimmed, lower-cased), so
// "System " cannot slip past as a different account.
func AIActorIsReserved(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case AIActorSystem, AIActorUnknown, OperatorActor:
		return true
	}
	return false
}

// AICallStart opens one ledger row (status dispatching) BEFORE the physical call.
//
// ATTRIBUTION IS BY ACCOUNT ID, FIXED AT WRITE TIME (D-10). A nil ActorAdminID is not "nobody": the
// store's INSERT resolves it from Actor there and then — the admins row carrying that username at the
// moment of the call — so a row stays with the account that made it even after that account is
// deleted and another is created under the same username. It stays NULL for a reserved pseudo-actor
// (AIActorSystem, AIActorUnknown — never looked up) and when no admin carries the username (an
// account already gone).
type AICallStart struct {
	OccurredAt   time.Time // UTC
	DayLocal     string    // YYYY-MM-DD in the budget timezone (BudgetDayKey); aiprov.Ledger fills it when empty
	ProviderKey  string    // the BILLING transport
	Model        string    // the requested model
	Purpose      string
	Actor        string // the JWT username; AIActorSystem / AIActorUnknown when nobody asked
	ActorAdminID *int   // admins.id when the caller knows it; nil = the store resolves it (see above)
	RunID        *int
	AttemptNo    *int
	CallNo       int // ≥ 1; 0 is read as 1
	FallbackFrom string
}

// AICallEnd finalises a ledger row. Nil pointers and empty strings leave the column as it is (NULL on
// a row that is still dispatching), so the collect of an async call keeps what the submit wrote.
type AICallEnd struct {
	Status           string
	ErrorCode        string
	HTTPStatus       *int
	Engaged          *bool
	RequestID        string
	ModelActual      string
	PromptTokens     *int
	CompletionTokens *int
	CachedTokens     *int
	ReasoningTokens  *int
	Units            *decimal.Decimal
	Unit             string
	CostUSD          decimal.NullDecimal // invalid = unknown, never zero
	CostSource       string
	PriceVersion     string
	LatencyMs        *int
}

// AISpendReport is the spend of an inclusive range of day_local days. Every USD is NULL (invalid)
// when no row of its group carries a price: unknown is never shown as zero.
type AISpendReport struct {
	FromDay, ToDay string
	Timezone       string // design_settings.budget_timezone: the zone the days are counted in
	TotalUSD       decimal.NullDecimal
	Calls          int
	Failed         int
	Unpriced       int
	ByProvider     []AISpendByProvider
	ByActor        []AISpendByActor
}

// AISpendByProvider — our ledger's number beside the provider's own (ai_provider_cost_daily).
//
// TheirBucketTZ is the zone THEIR days are days of (ai_provider_cost_daily.bucket_tz, D-17): "UTC" for
// the cost APIs that bucket by UTC day (OpenAI, Anthropic, fal), the organisation's budget zone for
// OpenRouter (whose days the worker closes itself at local midnight, B-30), "" when the period has no
// row of theirs. Our days are the report's Timezone; the two are labelled side by side, never
// re-bucketed.
type AISpendByProvider struct {
	ProviderKey   string              `db:"provider_key"`
	OurUSD        decimal.NullDecimal `db:"our_usd"`
	TheirUSD      decimal.NullDecimal `db:"their_usd"`
	TheirBucketTZ string              `db:"their_bucket_tz"`
	Calls         int                 `db:"calls"`
	Failed        int                 `db:"failed"`
	Unpriced      int                 `db:"unpriced"`
}

// AISpendByActor — who spent it, on what, through which provider and model.
type AISpendByActor struct {
	Actor        string              `db:"actor"`
	ActorAdminID *int                `db:"actor_admin_id"`
	Purpose      string              `db:"purpose"`
	ProviderKey  string              `db:"provider_key"`
	Model        string              `db:"model"`
	USD          decimal.NullDecimal `db:"usd"`
	Calls        int                 `db:"calls"`
}

// AICostDaily is one ai_provider_cost_daily row: the provider's own number for one day.
//
// Day is the provider's bucket AS IT REPORTS IT, and BucketTZ names the zone that day is a day of
// (D-17, 0379): "" = UTC, the zone of the cost APIs that bucket by day. OpenRouter has no day bucket;
// its row is the difference of two readings of its cumulative counter taken at LOCAL midnights, so
// its day is a day of the organisation's budget zone and says so (B-30, AIUsageSnapshot).
type AICostDaily struct {
	ProviderKey string
	Day         string // YYYY-MM-DD, in BucketTZ
	AmountUSD   decimal.Decimal
	Currency    string // "" = USD
	BucketTZ    string // "" = UTC
	FetchedAt   time.Time
}

// AICostBucketUTC is the bucket zone of every provider cost API that buckets by day
// (ai_provider_cost_daily.bucket_tz default, 0379).
const AICostBucketUTC = "UTC"

// AIUsageSnapshot is one ai_provider_usage_snapshot row (0380, D-17, B-30): the BASE a provider's day
// is measured from, for a provider whose API answers only a cumulative counter (OpenRouter's
// /api/v1/key data.usage — the key's spend since it was issued). The reconciliation worker reads the
// counter right after each LOCAL midnight; the reading minus the base is the day just closed, and the
// reading becomes the next day's base. One row per provider, persisted because every deploy is a
// restart and a base held in memory would lose the day it was opened for.
//
// Day is the local day this reading is the base OF (YYYY-MM-DD in BucketTZ): the day whose midnight it
// was taken at, or — when the base had to be taken again (the first reading ever, a counter that went
// down, a missed midnight) — the day it was taken on. BucketTZ is the zone that day is a day of; a base
// of another zone than today's budget zone is never diffed against (its midnight is not ours).
type AIUsageSnapshot struct {
	ProviderKey string
	UsageUSD    decimal.Decimal
	Day         string
	BucketTZ    string
	TakenAt     time.Time
}
