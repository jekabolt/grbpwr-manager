package feature

import (
	"slices"
	"sort"
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/rbac"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
)

func TestDefaultOnGolden(t *testing.T) {
	want := []Key{
		Tasks,
		Files,
		Media,
		Models,
		Fittings,
		Materials,
		Production,
		TechCards,
	}
	if got := DefaultOn(); !slices.Equal(got, want) {
		t.Fatalf("DefaultOn() = %v, want %v", got, want)
	}

	flags := make(map[Key]bool, len(catalog))
	for _, info := range Catalog() {
		flags[info.Key] = info.DefaultOn
	}
	for _, key := range want {
		if !flags[key] {
			t.Errorf("catalog does not mark %q default-on", key)
		}
		delete(flags, key)
	}
	for key, on := range flags {
		if on {
			t.Errorf("catalog unexpectedly marks %q default-on", key)
		}
	}
}

func TestCatalogHasStableKeysAndGroups(t *testing.T) {
	wantGroups := map[string][]Key{
		"operations": {Analytics, Accounting, Orders, Fulfillment, Tasks, Files},
		"catalog":    {Products, Media, Hero, Promo, EmailCampaigns, Archive},
		"production": {Models, Fittings, TechCards, Materials, Production},
		"members":    {Membership, Support},
		"admin":      {Settings, AI, AIProviders, LocalAccounts},
	}
	gotGroups := make(map[string][]Key, len(wantGroups))
	seen := make(map[Key]bool, len(catalog))
	for _, info := range Catalog() {
		if seen[info.Key] {
			t.Errorf("duplicate catalog key %q", info.Key)
		}
		seen[info.Key] = true
		if info.Title == "" || info.Title != lower(info.Title) {
			t.Errorf("title for %q must be lowercase, got %q", info.Key, info.Title)
		}
		gotGroups[info.Group] = append(gotGroups[info.Group], info.Key)
	}
	for group, want := range wantGroups {
		if got := gotGroups[group]; !slices.Equal(got, want) {
			t.Errorf("group %q = %v, want %v", group, got, want)
		}
		delete(gotGroups, group)
	}
	if len(gotGroups) != 0 {
		t.Errorf("unexpected catalog groups: %v", gotGroups)
	}
	if Valid(Core) {
		t.Error("core must not be a switchable catalog key")
	}
	if Valid(Key("unknown")) {
		t.Error("unknown key reported valid")
	}
	for _, key := range []Key{AIProviders, LocalAccounts} {
		if !catalogInfo(key).TeamOneOnly {
			t.Errorf("%q must be team-one-only", key)
		}
	}
}

func lower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

func catalogInfo(key Key) Info {
	for _, info := range catalog {
		if info.Key == key {
			return info
		}
	}
	return Info{}
}

func TestEveryAdminMethodHasFeature(t *testing.T) {
	for _, method := range pb_admin.AdminService_ServiceDesc.Methods {
		keys, ok := ForMethod(rbac.MethodPrefix + method.MethodName)
		if !ok {
			t.Errorf("admin method %s has no feature mapping", method.MethodName)
			continue
		}
		if len(keys) == 0 {
			t.Errorf("admin method %s has an empty feature mapping", method.MethodName)
		}
		for _, key := range keys {
			if key != Core && !Valid(key) {
				t.Errorf("admin method %s maps to unknown feature %q", method.MethodName, key)
			}
		}
	}
}

func TestOverridesNameRealMethods(t *testing.T) {
	live := make(map[string]bool, len(pb_admin.AdminService_ServiceDesc.Methods))
	for _, method := range pb_admin.AdminService_ServiceDesc.Methods {
		live[method.MethodName] = true
	}

	for name := range methodOverrides {
		if !live[name] {
			t.Errorf("override %q has no AdminService method", name)
		}
	}
}

func TestAISpendingRPCsRequireDomainAndAI(t *testing.T) {
	// This table is deliberately independent of methodOverrides: it pins the
	// result of the handler sweep so adding or removing a paid RPC is a reviewable
	// test change.
	want := []struct {
		name   string
		domain Key
	}{
		{name: "AutoTranslateEmailCampaign", domain: EmailCampaigns},
		{name: "DraftFittingEdits", domain: Fittings},
		{name: "EnhanceText", domain: TechCards},
		{name: "SuggestPrompts", domain: TechCards},
		{name: "SuggestCallouts", domain: TechCards},
		{name: "AnalyzeTechCardConstruction", domain: TechCards},
		{name: "SuggestPatternPieces", domain: TechCards},
		{name: "ClassifyPatternPages", domain: TechCards},
		{name: "SuggestAssemblySkeleton", domain: TechCards},
		{name: "SuggestTechCardSeamHints", domain: TechCards},
		{name: "StartDesignRun", domain: TechCards},
		{name: "DraftDesignIdea", domain: TechCards},
		{name: "GenerateDesignQuiz", domain: TechCards},
		{name: "SuggestDesignParts", domain: TechCards},
		{name: "SuggestDesignPartsCard", domain: TechCards},
		{name: "GenerateDesignJoins", domain: TechCards},
		{name: "TranslateFields", domain: Core},
		{name: "TranscribeVoice", domain: Core},
	}

	seen := make(map[string]bool, len(want))
	for _, tc := range want {
		seen[tc.name] = true
		got, ok := ForMethod(rbac.MethodPrefix + tc.name)
		if !ok {
			t.Errorf("%s is unmapped", tc.name)
			continue
		}
		if expected := []Key{tc.domain, AI}; !slices.Equal(got, expected) {
			t.Errorf("%s requires %v, want %v", tc.name, got, expected)
		}
	}

	var extra []string
	for name, keys := range methodOverrides {
		if slices.Contains(keys, AI) && !seen[name] {
			extra = append(extra, name)
		}
	}
	sort.Strings(extra)
	if len(extra) != 0 {
		t.Errorf("unlisted AI-spending overrides: %v", extra)
	}
}

func TestExplicitMethodOverrides(t *testing.T) {
	tests := []struct {
		name string
		want []Key
	}{
		{name: "CreateMaterial", want: []Key{Materials}},
		{name: "GetCostingFxRates", want: []Key{Materials}},
		{name: "ListSuppliers", want: []Key{Materials}},
		{name: "GetAiProvidersConfig", want: []Key{AIProviders}},
		{name: "CreateAccount", want: []Key{LocalAccounts}},
		{name: "DeleteAccount", want: []Key{LocalAccounts}},
		{name: "UpdateAccountPermissions", want: []Key{LocalAccounts}},
		{name: "SetAccountDisabled", want: []Key{LocalAccounts}},
		{name: "GetCurrentAccount", want: []Key{Core}},
		{name: "CopyLibraryFileToMedia", want: []Key{Media, Files}},
		{name: "ListLibraryItems", want: []Key{Core}},
		{name: "MoveLibraryItems", want: []Key{Core}},
	}
	for _, tc := range tests {
		got, ok := ForMethod(rbac.MethodPrefix + tc.name)
		if !ok || !slices.Equal(got, tc.want) {
			t.Errorf("ForMethod(%s) = %v, %v; want %v, true", tc.name, got, ok, tc.want)
		}
	}
	if keys, ok := ForMethod("/other.Service/CreateMaterial"); ok || keys != nil {
		t.Errorf("non-admin method mapped as %v, %v", keys, ok)
	}
}

func TestForRoute(t *testing.T) {
	tests := []struct {
		method  string
		pattern string
		want    Key
	}{
		{method: "POST", pattern: "/api/files/upload", want: Files},
		{method: "POST", pattern: "/api/files/{id}/preview", want: Files},
		{method: "GET", pattern: "/api/files/proxy", want: Core},
		{method: "POST", pattern: "/api/techcard-archive/upload", want: TechCards},
		{method: "POST", pattern: "/api/uploads/presign", want: Core},
		{method: "POST", pattern: "/api/files/upload-complete", want: Files},
		{method: "POST", pattern: "/api/content/image-complete", want: Media},
		{method: "POST", pattern: "/api/techcard-archive/upload-complete", want: TechCards},
		{method: "GET", pattern: "/api/p/{token}", want: Core},
		{method: "HEAD", pattern: "/api/p/{token}", want: Core},
		{method: "GET", pattern: "/api/pv/{token}", want: Core},
		{method: "HEAD", pattern: "/api/pv/{token}", want: Core},
		{method: "GET", pattern: "/api/rp/{token}", want: Core},
		{method: "HEAD", pattern: "/api/rp/{token}", want: Core},
		{method: "GET", pattern: "/api/f/{token}", want: Core},
		{method: "HEAD", pattern: "/api/f/{token}", want: Core},
	}
	for _, tc := range tests {
		got, ok := ForRoute(tc.method, tc.pattern)
		if !ok || !slices.Equal(got, []Key{tc.want}) {
			t.Errorf("ForRoute(%s %s) = %v, %v; want [%s], true", tc.method, tc.pattern, got, ok, tc.want)
		}
	}
	for _, unknown := range []route{
		{method: "POST", pattern: "/api/unknown"},
		{method: "GET", pattern: "/api/files/upload"},
		{method: "get", pattern: "/api/p/{token}"},
	} {
		if keys, ok := ForRoute(unknown.method, unknown.pattern); ok || keys != nil {
			t.Errorf("unknown route %s %s mapped as %v, %v", unknown.method, unknown.pattern, keys, ok)
		}
	}
}

func TestEffective(t *testing.T) {
	t.Run("team one all", func(t *testing.T) {
		got := Effective(1, "all", nil)
		for _, info := range catalog {
			if !got[info.Key] {
				t.Errorf("%q is off", info.Key)
			}
		}
	})

	t.Run("team two standard", func(t *testing.T) {
		got := Effective(2, "standard", nil)
		on := make(map[Key]bool, len(defaultOn))
		for _, key := range defaultOn {
			on[key] = true
		}
		for _, info := range catalog {
			if got[info.Key] != on[info.Key] {
				t.Errorf("%q = %v, want %v", info.Key, got[info.Key], on[info.Key])
			}
		}
	})

	t.Run("overrides", func(t *testing.T) {
		got := Effective(2, "standard", map[string]bool{
			string(Tasks):  false,
			string(Orders): true,
			"unknown":      true,
		})
		if got[Tasks] || !got[Orders] {
			t.Errorf("overrides not applied: tasks=%v orders=%v", got[Tasks], got[Orders])
		}
		if len(got) != len(catalog) {
			t.Errorf("unknown override leaked into result: len=%d, want %d", len(got), len(catalog))
		}
	})

	t.Run("team one only forced off", func(t *testing.T) {
		got := Effective(2, "all", map[string]bool{
			string(AIProviders):   true,
			string(LocalAccounts): true,
		})
		if got[AIProviders] || got[LocalAccounts] {
			t.Errorf("team-one-only features enabled: ai_providers=%v local_accounts=%v", got[AIProviders], got[LocalAccounts])
		}
		for _, info := range catalog {
			if !info.TeamOneOnly && !got[info.Key] {
				t.Errorf("profile all left %q off", info.Key)
			}
		}
	})

	t.Run("team one standard override", func(t *testing.T) {
		got := Effective(1, "standard", map[string]bool{string(AIProviders): true})
		if !got[AIProviders] || got[LocalAccounts] {
			t.Errorf("team one overrides/defaults wrong: ai_providers=%v local_accounts=%v", got[AIProviders], got[LocalAccounts])
		}
	})
}

func TestAllowed(t *testing.T) {
	effective := map[Key]bool{Files: true, AI: true, TechCards: false}
	tests := []struct {
		name string
		keys []Key
		want bool
	}{
		{name: "empty", keys: nil, want: false},
		{name: "core", keys: []Key{Core}, want: true},
		{name: "enabled", keys: []Key{Files}, want: true},
		{name: "all enabled", keys: []Key{Core, Files, AI}, want: true},
		{name: "one disabled", keys: []Key{TechCards, AI}, want: false},
		{name: "unknown", keys: []Key{Key("unknown")}, want: false},
	}
	for _, tc := range tests {
		if got := Allowed(effective, tc.keys); got != tc.want {
			t.Errorf("%s: Allowed(%v) = %v, want %v", tc.name, tc.keys, got, tc.want)
		}
	}
}

// TestNewTeamOpensTechCardsAndProduction — X7: a freshly approved team must be able to load the
// tech-card list, the card page and production. Approval writes no team_feature rows
// (platformstore console.go ApproveTeam only moves the status) and team.profile defaults to
// 'standard' (platformstore/sql/0001_control_plane.sql), so the team runs on Effective with no
// overrides. The names are every adminService call made by a useQuery on load in the client's
// managers/tech-cards, managers/tech-card, managers/production-runs and page/useStyleEconomics.ts.
func TestNewTeamOpensTechCardsAndProduction(t *testing.T) {
	eff := Effective(2, "standard", nil)
	onLoad := []string{
		"CheckProductionRunReadiness", "GetAlertSettings", "GetDesignEditLayer", "GetDesignRun",
		"GetOperationWorkCatalog", "GetProductionRun", "GetProductionRunCutPlan",
		"GetProductionRunMaterialPlan", "GetSample", "GetStyleCostEstimate", "GetStyleEconomics",
		"GetStylePipeline", "GetStyleSizeChart", "GetTechCard", "GetTechCardConstructionAudit",
		"GetTechCardMarker", "GetTechCardReadiness", "GetTechCardRelease", "ListAdmins",
		"ListCostingMigrationExceptions", "ListDesignRuns", "ListFittings", "ListMaterialStock",
		"ListProductionRunCutReceipts", "ListProductionRunLays", "ListProductionRuns",
		"ListSampleSubstitutions", "ListSamples", "ListStyleAssembly", "ListStyleFileProjects",
		"ListTechCardDevExpenses", "ListTechCardFabricDirectionGaps", "ListTechCardReleases",
		"ListTechCardRoleAssignments", "ListTechCardSnapshots", "ListTechCards",
		"PreviewDesignRunInputs",
		// The card's own save (style facts and the size chart behind season / age group).
		"UpdateStyle", "UpdateStyleSizeChart",
	}
	for _, name := range onLoad {
		keys, ok := ForMethod(rbac.MethodPrefix + name)
		if !ok || !Allowed(eff, keys) {
			t.Errorf("%s needs %v (mapped %v): a new team bounces off the screen", name, keys, ok)
		}
	}
	// Only the alert-settings READ moved; the write and the products side of a colourway stay put.
	for name, want := range map[string]Key{
		"UpsertAlertSettings": Analytics,
		"GetColorwayByID":     Products,
		"ListStockChanges":    Products,
	} {
		if keys, _ := ForMethod(rbac.MethodPrefix + name); !slices.Equal(keys, []Key{want}) {
			t.Errorf("%s = %v, want [%s]", name, keys, want)
		}
	}
}

// TestNewTeamHasNoAI — owner, 20.11: a new team starts with ai off, so every paid AI RPC answers
// feature_off until the operator switches ai on; team one's profiles keep it (platformstore tests).
func TestNewTeamHasNoAI(t *testing.T) {
	eff := Effective(2, "standard", nil)
	if eff[AI] {
		t.Fatal("a new team starts with ai on")
	}
	for _, name := range []string{"TranscribeVoice", "StartDesignRun", "DraftFittingEdits", "EnhanceText"} {
		keys, ok := ForMethod(rbac.MethodPrefix + name)
		if !ok || Allowed(eff, keys) {
			t.Errorf("%s = %v on a new team, want feature_off", name, keys)
		}
	}
	if on := Effective(2, "standard", map[string]bool{string(AI): true}); !on[AI] {
		t.Error("the operator's ai switch does not turn it on")
	}
}
