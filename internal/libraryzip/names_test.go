package libraryzip

import (
	"database/sql"
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
)

func TestSanitizeAndDeduplicateNames(t *testing.T) {
	if got := SanitizeName(" ../bad\\name\x00.txt ", "file"); got != "__bad_name_.txt" {
		t.Fatalf("SanitizeName = %q", got)
	}
	used := nameSet{}
	want := []string{"look.jpg", "look (2).jpg", "look (3).jpg", ".env", ".env (2)"}
	got := []string{
		DeduplicateName("look.jpg", used), DeduplicateName("look.jpg", used), DeduplicateName("look.jpg", used),
		DeduplicateName(".env", used), DeduplicateName(".env", used),
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("name %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestPlanEntriesKeepsTreeAndDeduplicatesWithinFolder(t *testing.T) {
	s := &entity.LibraryFolderZip{
		Root: entity.LibraryFolder{Id: 1, Name: "Root"},
		Folders: []entity.LibraryFolder{
			{Id: 1, Name: "Root"},
			{Id: 2, ParentId: sql.NullInt64{Int64: 1, Valid: true}, Name: "Nested"},
			{Id: 3, ParentId: sql.NullInt64{Int64: 2, Valid: true}, Name: "../Final"},
		},
		Objects: []entity.LibraryFolderZipObject{
			{Source: entity.LibrarySourceMedia, Id: 1, FolderId: 1, Name: "same.jpg"},
			{Source: entity.LibrarySourceFile, Id: 2, FolderId: 1, Name: "same.jpg"},
			{Source: entity.LibrarySourceFile, Id: 3, FolderId: 3, Name: "deep.pdf"},
		},
	}
	plan := PlanEntries(s)
	if len(plan.Folders) != 2 || plan.Folders[0].Path != "Nested/" || plan.Folders[1].Path != "Nested/__Final/" {
		t.Fatalf("folders = %+v", plan.Folders)
	}
	want := []string{"Nested/__Final/deep.pdf", "same.jpg", "same (2).jpg"}
	if len(plan.Objects) != len(want) {
		t.Fatalf("objects = %+v", plan.Objects)
	}
	for i := range want {
		if plan.Objects[i].Path != want[i] {
			t.Fatalf("object %d = %q, want %q", i, plan.Objects[i].Path, want[i])
		}
	}
}
