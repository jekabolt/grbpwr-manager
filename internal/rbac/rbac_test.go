package rbac

import (
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
)

// TestEveryAdminMethodIsClassified is the safety net that makes fail-closed
// enforcement safe: every method of AdminService must be either mapped to a
// section requirement or explicitly allowlisted. A newly added admin RPC that is
// forgotten here fails this test instead of silently shipping unprotected (the
// interceptor denies unmapped methods).
func TestEveryAdminMethodIsClassified(t *testing.T) {
	for _, m := range pb_admin.AdminService_ServiceDesc.Methods {
		full := MethodPrefix + m.MethodName
		req, allowlisted, known := Lookup(full)
		switch {
		case allowlisted:
			// fine: any authenticated account may call it.
		case known:
			if !ValidSection(req.Section) {
				t.Errorf("method %s maps to unknown section %q", m.MethodName, req.Section)
			}
			if !req.Access.Valid() {
				t.Errorf("method %s maps to invalid access %q", m.MethodName, req.Access)
			}
		default:
			t.Errorf("admin method %s is neither mapped to a section nor allowlisted; "+
				"add it to methodRequirements or allowlist in rbac.go", m.MethodName)
		}
	}
}

// The one-write seam gesture carries the same right as the two seam RPCs it replaces: a technologist
// with tech_cards:write must not be denied the new path while the old one still lets them through.
func TestChangeTechCardSeamsUsesTheSeamWriteAccess(t *testing.T) {
	want, _, known := Lookup(MethodPrefix + "UpsertTechCardSeams")
	if !known {
		t.Fatal("UpsertTechCardSeams is no longer mapped")
	}
	req, allowlisted, known := Lookup(MethodPrefix + "ChangeTechCardSeams")
	if allowlisted || !known {
		t.Fatalf("ChangeTechCardSeams must be section-gated (allowlisted=%v, known=%v)", allowlisted, known)
	}
	if req != want {
		t.Fatalf("ChangeTechCardSeams = %s:%s, want UpsertTechCardSeams' %s:%s", req.Section, req.Access, want.Section, want.Access)
	}
}

func TestDeleteTechCardPatternRevisionUsesTechCardWriteAccess(t *testing.T) {
	req, allowlisted, known := Lookup(MethodPrefix + "DeleteTechCardPatternRevision")
	if allowlisted || !known {
		t.Fatalf("DeleteTechCardPatternRevision must be section-gated (allowlisted=%v, known=%v)", allowlisted, known)
	}
	if req.Section != SectionTechCards || req.Access != entity.AccessWrite {
		t.Fatalf("DeleteTechCardPatternRevision = %s:%s, want %s:write", req.Section, req.Access, SectionTechCards)
	}
}

// A read-only (suspended) team keeps the reads a write grant opens: the grant is who may look, not
// whether the call changes anything. The grant itself does not move.
func TestReadsOnWriteGrantPassReadOnlyAndKeepTheGrant(t *testing.T) {
	// The list is pinned whole: a new entry is a decision that a handler and everything under it
	// write nothing, and it is made here, next to the reason, not by a quiet map edit.
	want := []string{"GetPatternProject", "ListPatternProjectRevisions", "ListPatternProjects"}
	got := make([]string, 0, len(readsOnWriteGrant))
	for name := range readsOnWriteGrant {
		got = append(got, name)
	}
	sort.Strings(got)
	if !slices.Equal(got, want) {
		t.Fatalf("readsOnWriteGrant = %v, want exactly %v", got, want)
	}
	for name := range readsOnWriteGrant {
		req, known := methodRequirements[name]
		if !known || req.Access != entity.AccessWrite || req.SuperOnly {
			t.Fatalf("%s: listed as a read on a write grant, but its requirement is %+v (known=%v)", name, req, known)
		}
		m := MethodPrefix + name
		if !ReadsOnly(m) {
			t.Errorf("%s must pass on a read-only team", name)
		}
		if Allow(m, false, map[string]entity.AccessLevel{req.Section: entity.AccessRead}) {
			t.Errorf("%s opened by a read grant: the write grant must still be required", name)
		}
		if !Allow(m, false, map[string]entity.AccessLevel{req.Section: entity.AccessWrite}) {
			t.Errorf("%s refused to its own write grant", name)
		}
	}
	for _, name := range []string{"GetPatternProject", "ListPatternProjects", "ListPatternProjectRevisions"} {
		if !ReadsOnly(MethodPrefix + name) {
			t.Errorf("%s must pass on a read-only team", name)
		}
	}
	// everything else with a write class stays a write, the pattern project's own mutations included
	for name, req := range methodRequirements {
		if _, listed := readsOnWriteGrant[name]; listed {
			continue
		}
		if got, want := ReadsOnly(MethodPrefix+name), req.Access == entity.AccessRead && !req.SuperOnly; got != want {
			t.Errorf("ReadsOnly(%s) = %v, want %v (%+v)", name, got, want, req)
		}
	}
	for name, lvl := range allowlist {
		if got, want := ReadsOnly(MethodPrefix+name), lvl == entity.AccessRead; got != want {
			t.Errorf("ReadsOnly(%s) = %v, want %v (allowlisted %s)", name, got, want, lvl)
		}
	}
	for _, m := range []string{MethodPrefix + "SavePatternProject", MethodPrefix + "DeletePatternProject", MethodPrefix + "NoSuchMethod", "/frontend.FrontendService/GetHero", ""} {
		if ReadsOnly(m) {
			t.Errorf("ReadsOnly(%q) must be false", m)
		}
	}
}

func TestPatternProjectsUseTechCardWriteAccess(t *testing.T) {
	methods := []string{
		"GetPatternProject", "ListPatternProjects", "ListPatternProjectRevisions",
		"SavePatternProject", "AttachPatternProject", "DetachPatternProject", "DeletePatternProject",
	}
	for _, method := range methods {
		req, allowlisted, known := Lookup(MethodPrefix + method)
		if allowlisted || !known {
			t.Fatalf("%s must be section-gated (allowlisted=%v, known=%v)", method, allowlisted, known)
		}
		if req.Section != SectionTechCards || req.Access != entity.AccessWrite {
			t.Errorf("%s = %s:%s, want %s:write", method, req.Section, req.Access, SectionTechCards)
		}
	}
}

// TestCostingIsGrantableFieldShapingSection guards the task-19 costing section: it is a
// valid, catalogued, round-trippable grant even though NO method maps to it (it redacts
// response fields rather than gating whole RPCs). A regression that drops it from the
// catalog would silently make every costing:* grant unparseable (fail closed → no access).
func TestCostingIsGrantableFieldShapingSection(t *testing.T) {
	if !ValidSection(SectionCosting) {
		t.Fatalf("costing is not a valid section")
	}
	inCatalog := false
	for _, s := range Sections() {
		if s.Key == SectionCosting {
			inCatalog = true
		}
	}
	if !inCatalog {
		t.Errorf("costing is missing from the grantable catalog")
	}
	// It is deliberately method-less: no RPC requires it (enforcement is field shaping).
	for name, req := range methodRequirements {
		if req.Section == SectionCosting {
			t.Errorf("method %s maps to costing, but costing is a field-shaping section with no methods", name)
		}
	}
	// A costing grant survives the JWT encode→parse round-trip at both access levels.
	for _, lvl := range []entity.AccessLevel{entity.AccessRead, entity.AccessWrite} {
		got := ParsePermissions(EncodePermissions([]entity.AdminPermission{{Section: SectionCosting, Access: lvl}}))
		if have, ok := got[SectionCosting]; !ok || !have.Covers(lvl) {
			t.Errorf("costing:%s did not round-trip through encode/parse (got %v, ok=%v)", lvl, have, ok)
		}
	}
}

// TestNoStaleMappings guards the other direction: every mapped/allowlisted method
// must still exist on AdminService, so renamed/removed RPCs don't leave dead
// entries that could mask a real gap.
func TestNoStaleMappings(t *testing.T) {
	live := make(map[string]struct{}, len(pb_admin.AdminService_ServiceDesc.Methods))
	for _, m := range pb_admin.AdminService_ServiceDesc.Methods {
		live[m.MethodName] = struct{}{}
	}
	for name := range methodRequirements {
		if _, ok := live[name]; !ok {
			t.Errorf("methodRequirements has %q but AdminService has no such method", name)
		}
	}
	for name := range allowlist {
		if _, ok := live[name]; !ok {
			t.Errorf("allowlist has %q but AdminService has no such method", name)
		}
	}
}

func TestModelMannequinPoseUsesModelRights(t *testing.T) {
	for method, access := range map[string]entity.AccessLevel{
		"GetModelMannequinPose": entity.AccessRead,
		"PutModelMannequinPose": entity.AccessWrite,
	} {
		req, allowlisted, known := Lookup(MethodPrefix + method)
		if allowlisted || !known {
			t.Fatalf("%s must be explicitly classified", method)
		}
		if req.Section != SectionModels || req.Access != access {
			t.Errorf("%s = %s:%s, want %s:%s", method, req.Section, req.Access, SectionModels, access)
		}
	}
}

// aiProviderMethods are the six RPCs of the AI providers panel (ai-providers plan A5).
var aiProviderMethods = []string{
	"GetAiProvidersConfig",
	"UpdateAiProvider",
	"SetAiProviderKey",
	"SetAiDefaults",
	"SetAiRoute",
	"GetAiSpendReport",
}

// TestAiMethodsAreSuperOnly is the owner's rule for the AI providers panel (plan A8, D-03): every one
// of its six RPCs, the reads included, is callable by a super account and by nobody else. The two
// callers that the rest of the RBAC lets through are the ones that matter here: a legacy pre-RBAC
// token (full access everywhere else, but not super) and a scoped account holding the section the
// entries are filed under (settings:write) — or, for that matter, every section at write.
//
// It also pins the SET of super-only methods to exactly these six, so the flag cannot quietly spread
// to a method a legacy token is still entitled to, nor drop off one of the six.
func TestAiMethodsAreSuperOnly(t *testing.T) {
	everySectionWrite := make(map[string]entity.AccessLevel, len(catalog))
	for _, s := range Sections() {
		everySectionWrite[s.Key] = entity.AccessWrite
	}
	callers := []struct {
		name  string
		super bool
		perms map[string]entity.AccessLevel
		want  bool
	}{
		{"token without super claim", false, nil, false},
		{"scoped settings:write", false, map[string]entity.AccessLevel{SectionSettings: entity.AccessWrite}, false},
		{"scoped every section at write", false, everySectionWrite, false},
		{"super", true, nil, true},
	}
	for _, m := range aiProviderMethods {
		full := MethodPrefix + m
		req, allowlisted, known := Lookup(full)
		if allowlisted || !known {
			t.Fatalf("%s must be classified in methodRequirements (allowlisted=%v, known=%v)", m, allowlisted, known)
		}
		if !req.SuperOnly {
			t.Errorf("%s must be SuperOnly", m)
		}
		if !req.ConsoleOnly || !ConsoleOnly(full) {
			t.Errorf("%s must be ConsoleOnly (teams mode: the console's, no team's)", m)
		}
		if !ValidSection(req.Section) || !req.Access.Valid() {
			t.Errorf("%s maps to an invalid requirement %s:%s", m, req.Section, req.Access)
		}
		for _, c := range callers {
			t.Run(m+"/"+c.name, func(t *testing.T) {
				if got := Allow(full, c.super, c.perms); got != c.want {
					t.Errorf("Authorize(%s) for %s = %v, want %v", m, c.name, got, c.want)
				}
			})
		}
	}

	var superOnly []string
	for name, r := range methodRequirements {
		if r.SuperOnly {
			superOnly = append(superOnly, name)
		}
	}
	sort.Strings(superOnly)
	want := slices.Clone(aiProviderMethods)
	sort.Strings(want)
	if !slices.Equal(superOnly, want) {
		t.Errorf("SuperOnly methods = %v, want exactly %v", superOnly, want)
	}

	// ConsoleOnly is the same six and nothing else: a seventh would vanish from every team at once.
	var consoleOnly []string
	for name, r := range methodRequirements {
		if r.ConsoleOnly {
			consoleOnly = append(consoleOnly, name)
		}
	}
	sort.Strings(consoleOnly)
	if !slices.Equal(consoleOnly, want) {
		t.Errorf("ConsoleOnly methods = %v, want exactly %v", consoleOnly, want)
	}
	for _, m := range []string{MethodPrefix + "ListOrders", MethodPrefix + "GetCurrentAccount", MethodPrefix + "NoSuchMethod", "/admin.PlatformService/ListTeams"} {
		if ConsoleOnly(m) {
			t.Errorf("ConsoleOnly(%s) = true", m)
		}
	}
}

// TestProjectTasksStayUnderTaskRights охраняет решение фазы 0322: «какие задачи у этого проекта»
// читается ФИЛЬТРОМ существующего ListTasks, а не отдельным RPC.
//
// Утверждение здесь ровно одно, и оно про ПРАВА, а не про экономию: пока обратный вопрос ходит
// через ListTasks, у него по построению те же tasks:read, что у доски. Отдельный RPC пришлось бы
// классифицировать заново, и живой соблазн — повесить его на files, раз он живёт на странице
// проекта. Тогда обладатель одного лишь files:read прочитал бы заголовки, исполнителей и сроки
// задач, которых ему не показывают нигде больше, — то есть проект стал бы боковым каналом к доске.
//
// Тест краснеет двумя способами: если ListTasks переклассифицируют, и если рядом заведут RPC с
// «project» и «task» в имени, которому дали права ФАЙЛОВ.
func TestProjectTasksStayUnderTaskRights(t *testing.T) {
	req, allowlisted, known := Lookup(MethodPrefix + "ListTasks")
	if allowlisted || !known {
		t.Fatal("ListTasks must stay classified: it is the only path to the tasks of a project")
	}
	if req.Section != SectionTasks || req.Access != entity.AccessRead {
		t.Errorf("ListTasks must require %s:read, got %s:%s", SectionTasks, req.Section, req.Access)
	}

	for name, r := range methodRequirements {
		lower := strings.ToLower(name)
		if !strings.Contains(lower, "task") || !strings.Contains(lower, "project") {
			continue
		}
		if r.Section == SectionFiles {
			t.Errorf("%s reads tasks of a project but is gated by %s — a person holding only "+
				"files:read would learn titles, assignees and deadlines of tasks they cannot see "+
				"anywhere else", name, SectionFiles)
		}
	}
}

// TestNoSuperClaimMeansNoAccess pins the removal of the pre-RBAC rule (teams §3): a token without
// the super claim and without perms reaches the allowlist and nothing else.
func TestNoSuperClaimMeansNoAccess(t *testing.T) {
	for _, m := range pb_admin.AdminService_ServiceDesc.Methods {
		full := MethodPrefix + m.MethodName
		_, allowlisted, _ := Lookup(full)
		if got := Allow(full, false, nil); got != allowlisted {
			t.Errorf("Allow(%s, no super, no perms) = %v, want %v", m.MethodName, got, allowlisted)
		}
		if got := Authorize(full, true, false, nil); got != allowlisted {
			t.Errorf("Authorize(%s, legacy, no super) = %v, want %v: legacy is ignored", m.MethodName, got, allowlisted)
		}
	}
}

// TestEveryAdminMethodHasAccessClass is G6: every AdminService method has an access class, so the
// read-only (suspended team) gate never meets an unclassified method.
func TestEveryAdminMethodHasAccessClass(t *testing.T) {
	for _, m := range pb_admin.AdminService_ServiceDesc.Methods {
		lvl, ok := Access(MethodPrefix + m.MethodName)
		if !ok || !lvl.Valid() {
			t.Errorf("admin method %s has no access class", m.MethodName)
		}
	}
	for _, s := range pb_admin.AdminService_ServiceDesc.Streams {
		lvl, ok := Access(MethodPrefix + s.StreamName)
		if !ok || !lvl.Valid() {
			t.Errorf("admin stream %s has no access class", s.StreamName)
		}
	}
	if _, ok := Access("/admin.AdminService/NoSuchMethod"); ok {
		t.Error("unknown method has an access class")
	}
	if _, ok := Access("/frontend.FrontendService/GetHero"); ok {
		t.Error("non-admin method has an access class")
	}
}

func TestAllowlistClasses(t *testing.T) {
	want := map[string]entity.AccessLevel{
		"GetDictionary":              entity.AccessRead,
		"ListUsedValues":             entity.AccessRead,
		"RenameUsedValue":            entity.AccessWrite,
		"GetCurrentAccount":          entity.AccessRead,
		"ListAccountSections":        entity.AccessRead,
		"GetWorkshopSettings":        entity.AccessRead,
		"ListAdmins":                 entity.AccessRead,
		"SetAccountSpecialties":      entity.AccessWrite,
		"TranslateFields":            entity.AccessWrite,
		"TranscribeVoice":            entity.AccessWrite,
		"ListTeamMembers":            entity.AccessRead,
		"GetTeamStorage":             entity.AccessRead,
		"GetShop":                    entity.AccessRead,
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
		"GetLibraryFolderAccess":     entity.AccessRead,
		"SetLibraryFolderAccess":     entity.AccessWrite,
		"RotateLibraryFolderLink":    entity.AccessWrite,
		"LeaveTeam":                  entity.AccessWrite,
	}
	if len(allowlist) != len(want) {
		t.Errorf("allowlist has %d entries, want %d", len(allowlist), len(want))
	}
	for name, lvl := range want {
		if got, ok := Access(MethodPrefix + name); !ok || got != lvl {
			t.Errorf("Access(%s) = %q, %v; want %q", name, got, ok, lvl)
		}
	}
	for _, m := range aiProviderMethods {
		if got, _ := Access(MethodPrefix + m); got != entity.AccessWrite {
			t.Errorf("SuperOnly %s must be write on a read-only team, got %q", m, got)
		}
	}
}

// mutatingPrefixes name methods that change state. None of them may be classed read, or a
// suspended team could call it.
var mutatingPrefixes = []string{
	"Create", "Update", "Delete", "Set", "Add", "Remove", "Upsert", "Import",
	"Generate", "Run", "Start", "Cancel",
}

// readByDesign are mutating-prefix names that really are reads, each with its reason.
var readByDesign = map[string]string{
	"CreateLibraryFolderZipLink": "mints a short-lived read capability without changing server state",
}

func TestNoMutatingMethodIsRead(t *testing.T) {
	for _, m := range pb_admin.AdminService_ServiceDesc.Methods {
		name := m.MethodName
		mutating := false
		for _, p := range mutatingPrefixes {
			if strings.HasPrefix(name, p) {
				mutating = true
				break
			}
		}
		if !mutating {
			continue
		}
		lvl, _ := Access(MethodPrefix + name)
		if lvl == entity.AccessRead {
			if _, ok := readByDesign[name]; !ok {
				t.Errorf("%s looks mutating but is classed read", name)
			}
		}
	}
	for name := range readByDesign {
		if lvl, _ := Access(MethodPrefix + name); lvl != entity.AccessRead {
			t.Errorf("readByDesign %s is no longer read (%q); drop the exception", name, lvl)
		}
	}
}

func TestAllowPreRBAC(t *testing.T) {
	if !AllowPreRBAC(MethodPrefix + "ListOrders") {
		t.Error("a pre-RBAC token must keep a scoped read")
	}
	if !AllowPreRBAC(MethodPrefix + "UpdateColorway") {
		t.Error("a pre-RBAC token must keep a scoped write")
	}
	if AllowPreRBAC(MethodPrefix + "UpdateAiProvider") {
		t.Error("a pre-RBAC token is not super: super-only methods stay closed")
	}
}

// altMethods is the whole set of methods a second section may grant (X7). A new Alt anywhere else
// fails TestOnlyTheCardMethodsCarryAlt: widening a member's reach is a decision, not a side effect.
var altMethods = map[string]Requirement{
	"GetStyleSizeChart":    {Section: SectionProducts, Access: entity.AccessRead, Alt: SectionTechCards},
	"UpdateStyleSizeChart": {Section: SectionProducts, Access: entity.AccessWrite, Alt: SectionTechCards},
	"UpdateStyle":          {Section: SectionProducts, Access: entity.AccessWrite, Alt: SectionTechCards},
	"GetStyleEconomics":    {Section: SectionAnalytics, Access: entity.AccessRead, Alt: SectionCosting},
	"GetAlertSettings":     {Section: SectionAnalytics, Access: entity.AccessRead, Alt: SectionTechCards},
}

func TestOnlyTheCardMethodsCarryAlt(t *testing.T) {
	for name, req := range methodRequirements {
		want, listed := altMethods[name]
		switch {
		case listed && req != want:
			t.Errorf("%s = %+v, want %+v", name, req, want)
		case !listed && req.Alt != "":
			t.Errorf("%s gained Alt %q; only %v may carry one", name, req.Alt, keys(altMethods))
		}
	}
	for name := range altMethods {
		if _, ok := methodRequirements[name]; !ok {
			t.Errorf("%s is in altMethods but not mapped", name)
		}
	}
}

func keys(m map[string]Requirement) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestAltNeedsTheSameAccess(t *testing.T) {
	read := map[string]entity.AccessLevel{SectionTechCards: entity.AccessRead, SectionCosting: entity.AccessRead}
	cases := []struct {
		method string
		perms  map[string]entity.AccessLevel
		want   bool
	}{
		{"GetStyleSizeChart", read, true},
		{"GetAlertSettings", read, true},
		{"GetStyleEconomics", read, true},
		{"UpdateStyleSizeChart", read, false},
		{"UpdateStyle", read, false},
		{"UpdateStyleSizeChart", map[string]entity.AccessLevel{SectionTechCards: entity.AccessWrite}, true},
		{"UpdateStyle", map[string]entity.AccessLevel{SectionTechCards: entity.AccessWrite}, true},
		// costing grants only economics, tech_cards does not grant economics
		{"GetStyleEconomics", map[string]entity.AccessLevel{SectionTechCards: entity.AccessWrite}, false},
		{"GetStyleSizeChart", map[string]entity.AccessLevel{SectionCosting: entity.AccessWrite}, false},
	}
	for _, c := range cases {
		if got := Allow(MethodPrefix+c.method, false, c.perms); got != c.want {
			t.Errorf("%s with %v: Allow = %v, want %v", c.method, c.perms, got, c.want)
		}
	}
}
func TestWorkshopSectionsKnown(t *testing.T) {
	for _, sec := range WorkshopSections {
		if !ValidSection(sec) {
			t.Fatalf("workshop section %q unknown", sec)
		}
	}
}

// Already-used values (dictionaries rework S2): both RPCs are allowlisted and the handler checks the
// records' own section per group (products / tech_cards). The table's part is only the access class:
// list is a read, rename a write, so a suspended team cannot rename.
func TestUsedValuesAccess(t *testing.T) {
	for _, c := range []struct {
		method string
		lvl    entity.AccessLevel
	}{
		{"ListUsedValues", entity.AccessRead},
		{"RenameUsedValue", entity.AccessWrite},
	} {
		if _, allowlisted, _ := Lookup(MethodPrefix + c.method); !allowlisted {
			t.Fatalf("%s is not allowlisted", c.method)
		}
		if lvl, _ := Access(MethodPrefix + c.method); lvl != c.lvl {
			t.Fatalf("%s access = %q, want %q", c.method, lvl, c.lvl)
		}
		if !Allow(MethodPrefix+c.method, false, map[string]entity.AccessLevel{}) {
			t.Fatalf("%s: the edge must let any account in; the handler decides", c.method)
		}
	}
}
