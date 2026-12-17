package aiprov

import "github.com/jekabolt/grbpwr-manager/internal/entity"

// Purpose groups — the admin → AI providers panel's headings (AiPurposeInfo.group). The text jobs
// are grouped by the AREA of the admin they run in (owner, 17.12: the routing is global, not tech
// card settings), so the panel reads «tasks & notes · shop · fitting · tech card · design», then
// images and 3d & video. The panel spells the headings (tasks → «tasks & notes», techcard → «tech
// card», 3d → «3d & video»); an older panel shows an unknown key as its own heading.
const (
	PurposeGroupTasks    = "tasks"
	PurposeGroupShop     = "shop"
	PurposeGroupFitting  = "fitting"
	PurposeGroupTechCard = "techcard"
	PurposeGroupDesign   = "design"
	PurposeGroupImages   = "images"
	PurposeGroup3D       = "3d"
)

// Purpose is one row of the panel's purposes catalogue: what a call is FOR, in words a person reads
// beside its route. Key is the ai_route.purpose / ai_usage_event.purpose word (entity.AIPurpose*);
// Capability is what its candidates must serve and is entity.AIPurposeCapability(Key), repeated here
// so the table reads whole — purposes_test.go holds the two together.
//
// Labels and hints are lowercase English and name WHERE IN THE ADMIN the purpose runs, because that
// is the question a person asks when a route or a bill line names it.
type Purpose struct {
	Key, Label, Hint, Group, Capability string
}

// purposes — one row per purpose seeded in 0373 (ai_route) and not retired since (0378 deletes the
// operations draft's route with its feature, O-66; 0384 seeds video.generate → runblob, B-32; 0385
// deletes the vector route with vector generation), in
// entity.AIPurposes()'s order. The 3d group carries the video purpose too: the panel heads it
// «3d & video» (the client's label; the group KEY stays `3d` so older clients keep their heading).
var purposes = []Purpose{
	{entity.AIPurposeTechCardEnhance, "text enhance",
		"the ✦ button on a tech card's text fields", PurposeGroupTechCard, entity.AICapabilityChat},
	{entity.AIPurposeTechCardAnalysis, "construction analysis",
		"tech card → analyse the construction", PurposeGroupTechCard, entity.AICapabilityChat},
	{entity.AIPurposeVoiceMarkdown, "voice to text",
		"the mic in a task description or a note — needs a model that hears audio", PurposeGroupTasks, entity.AICapabilityChat},
	{entity.AIPurposeEmailTranslate, "email translation",
		"email campaigns → auto-translate", PurposeGroupShop, entity.AICapabilityChat},
	{entity.AIPurposeShopTranslate, "shop translation",
		"product, collection and page fields → auto-translate", PurposeGroupShop, entity.AICapabilityChat},
	{entity.AIPurposeTechPackTranslate, "tech-pack translation",
		"tech card → tech pack: translate for the factory", PurposeGroupTechCard, entity.AICapabilityChat},
	{entity.AIPurposeFittingEdits, "fitting edits",
		"fitting → note: drafts change requests from the note", PurposeGroupFitting, entity.AICapabilityChat},
	{entity.AIPurposeDesignDraftIdea, "draft the idea",
		"design → moodboard: draft the idea from its pictures and words", PurposeGroupDesign, entity.AICapabilityChat},
	{entity.AIPurposeDesignQuiz, "design quiz",
		"design → moodboard: ask me — the questions the model asks about the garment", PurposeGroupDesign, entity.AICapabilityChat},
	{entity.AIPurposeDesignParts, "flat parts",
		"design → paint: names the parts of a side's flat", PurposeGroupDesign, entity.AICapabilityChat},
	{entity.AIPurposeCalloutSuggest, "callout suggestions",
		"artifacts → the sheet: suggest ✦ places the callouts the card's data implies", PurposeGroupDesign, entity.AICapabilityChat},
	{entity.AIPurposeDesignJoins, "flat joins",
		"design → flat: writes the garment's join list from its reference photos", PurposeGroupDesign, entity.AICapabilityChat},
	{entity.AIPurposePatternPieces, "pattern piece names",
		"tech card → patterns → import: names the numbered pieces of an imported pattern", PurposeGroupTechCard, entity.AICapabilityChat},
	{entity.AIPurposePatternPages, "pattern page roles",
		"tech card → patterns → import: says what each page of a pattern file is (tile, overview, instructions …)", PurposeGroupTechCard, entity.AICapabilityChat},
	{entity.AIPurposeAssemblySkeleton, "assembly skeleton",
		"tech card → operations → suggest skeleton → ask ai: a second opinion on the order, the ambiguous joins and plausibility", PurposeGroupTechCard, entity.AICapabilityChat},
	{entity.AIPurposeTechCardSeams, "seam hints",
		"tech card → seams: piece roles and the joins map, once per card input", PurposeGroupTechCard, entity.AICapabilityChat},
	{entity.AIPurposeBoardLabel, "board labels",
		"design → moodboard: the view of a target picture, a first read of a new picture", PurposeGroupDesign, entity.AICapabilityChat},
	{entity.AIPurposeBoardRead, "board read",
		"design → moodboard: an unclear view, the detail a picture shows", PurposeGroupDesign, entity.AICapabilityChat},
	{entity.AIPurposePlaygroundIdeas, "prompt ideas",
		"the ideas ▾ button beside a playground prompt", PurposeGroupDesign, entity.AICapabilityChat},
	{entity.AIPurposeImageGenerate, "design images",
		"flat, render, recolour, pattern, playground tiles", PurposeGroupImages, entity.AICapabilityImage},
	{entity.AIPurposeImageCutout, "background removal",
		"cutout: a picture without its background", PurposeGroupImages, entity.AICapabilityCutout},
	{entity.AIPurposeImageExtend, "extend image",
		"playground: grow a picture past its edges", PurposeGroupImages, entity.AICapabilityEdit},
	{entity.AIPurposeImageInpaint, "retouch a zone",
		"playground: repaint a painted zone of a picture", PurposeGroupImages, entity.AICapabilityEdit},
	{entity.AIPurposeThreed, "3d build",
		"design → 3d: the garment model built from its flats", PurposeGroup3D, entity.AICapabilityThreed},
	{entity.AIPurposeVideoGenerate, "video clip",
		"playground → image to video: a short clip from one picture of the card", PurposeGroup3D, entity.AICapabilityVideo},
}

// Purposes returns the catalogue in the panel's fixed order. A copy on every call.
func Purposes() []Purpose {
	return append([]Purpose(nil), purposes...)
}

// PurposeInfo finds one purpose by key.
func PurposeInfo(key string) (Purpose, bool) {
	for _, p := range purposes {
		if p.Key == key {
			return p, true
		}
	}
	return Purpose{}, false
}
