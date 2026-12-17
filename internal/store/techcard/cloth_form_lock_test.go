package techcard

import (
	"os"
	"strings"
	"testing"
)

// THE CLOTH FORM SAVE JUDGES THE STRUCTURE AFTER THE CARD LOCK, WHICH NO VALUE CAN SHOW.
//
// The save refuses a shape whose pieces or seams moved; the card save may delete a piece in the
// meantime. The card row must be taken FOR UPDATE before any read of the sources, or the structure is
// judged as it was before a concurrent save. And the shape is a cache, not card content: it never
// bumps lock_version, or the form's autosave would abort because a drape finished.
func TestClothFormSaveLocksTheCardRowFirstAndNeverBumpsLockVersion(t *testing.T) {
	body := funcBody(t, "cloth_form.go", "func (s *Store) SaveTechCardClothForm")
	lock := strings.Index(body, "lockTechCardRow(")
	if lock < 0 {
		t.Fatal("the cloth form save no longer locks the card row")
	}
	for _, after := range []string{"requireClothFormSlot(", "loadClothFormSources(", "storeutil.Exec", "storeutil.Query"} {
		if at := strings.Index(body, after); at >= 0 && at < lock {
			t.Fatalf("%q runs before lockTechCardRow: the snapshot would open before the lock", after)
		}
	}
	src, err := os.ReadFile("cloth_form.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(src), "\n") {
		code := strings.TrimSpace(line)
		if strings.HasPrefix(code, "//") {
			continue
		}
		if strings.Contains(code, "lock_version") {
			t.Fatalf("cloth_form.go touches lock_version (%q): a stored shape must never bump the card's optimistic lock", code)
		}
	}
}
