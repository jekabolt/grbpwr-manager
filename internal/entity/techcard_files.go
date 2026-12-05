package entity

import (
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Roles of the library folders the server keeps for tech card files (library_folder.system_role,
// 0492). The tree is library / <collection> / <item> / {dxf, moodboard, prototyping, fittings, other},
// with one <YYYY-MM-DD> folder per fitting under fittings. The server finds its folders by role and
// card (fitting, collection key), never by name.
const (
	LibraryFolderRoleCollection  = "collection"
	LibraryFolderRoleItem        = "item"
	LibraryFolderRoleDxf         = "dxf"
	LibraryFolderRoleMoodboard   = "moodboard"
	LibraryFolderRolePrototyping = "prototyping"
	LibraryFolderRoleFittings    = "fittings"
	LibraryFolderRoleFitting     = "fitting"
	LibraryFolderRoleOther       = "other"
)

// TechCardFileSubfolderRoles are the item folder's subfolders, each named after its role.
func TechCardFileSubfolderRoles() []string {
	return []string{
		LibraryFolderRoleDxf, LibraryFolderRoleMoodboard, LibraryFolderRolePrototyping,
		LibraryFolderRoleFittings, LibraryFolderRoleOther,
	}
}

// IsTechCardFolderRole reports whether role is one of the roles above.
func IsTechCardFolderRole(role string) bool {
	switch role {
	case LibraryFolderRoleCollection, LibraryFolderRoleItem, LibraryFolderRoleDxf, LibraryFolderRoleMoodboard,
		LibraryFolderRolePrototyping, LibraryFolderRoleFittings, LibraryFolderRoleFitting, LibraryFolderRoleOther:
		return true
	}
	return false
}

const (
	// TechCardNoCollectionFolder names the collection folder of cards with an empty collection.
	TechCardNoCollectionFolder = "no collection"
	// TechCardUntitledFolder names the item folder of a card with neither style number nor name.
	TechCardUntitledFolder = "untitled"
)

// TechCardCollectionKey is a collection's identity among the system folders: tech_card.collection
// trimmed, lowercased, inner whitespace collapsed. "" = no collection. Two cards whose collections
// differ only in case or spacing share one folder.
// It is cut to TechCardCollectionKeyMaxLen, the width of library_folder.system_key.
func TechCardCollectionKey(collection string) string {
	k := strings.ToLower(strings.Join(strings.Fields(collection), " "))
	return strings.TrimSpace(truncateRunes(k, TechCardCollectionKeyMaxLen))
}

// TechCardCollectionKeyMaxLen is the width of library_folder.system_key (VARCHAR(191)).
const TechCardCollectionKeyMaxLen = 191

// TechCardCollectionFolderName is the folder name for a collection key.
func TechCardCollectionFolderName(key string) string {
	if n := libraryFolderSafeName(key); n != "" {
		return n
	}
	return TechCardNoCollectionFolder
}

// TechCardItemFolderName is "<style_number> <name>" lowercased; the style number alone or the name
// alone when the other is empty; "untitled" when both are. Never an id.
func TechCardItemFolderName(styleNumber, name string) string {
	parts := make([]string, 0, 2)
	for _, p := range []string{styleNumber, name} {
		if p = strings.TrimSpace(p); p != "" {
			parts = append(parts, p)
		}
	}
	if n := libraryFolderSafeName(strings.Join(parts, " ")); n != "" {
		return n
	}
	return TechCardUntitledFolder
}

// TechCardFittingFolderName is the fitting date as YYYY-MM-DD; two fittings on one day are told
// apart by LibraryFolderNameCandidate's suffix, in fitting id order.
func TechCardFittingFolderName(date time.Time) string {
	return date.Format(time.DateOnly)
}

// LibraryFolderNameCandidate is the n-th name to try for a system folder: base for n <= 1, then
// "base (2)", "base (3)"… The base is cut so the whole name stays within LibraryFolderNameMaxLen.
func LibraryFolderNameCandidate(base string, n int) string {
	if n <= 1 {
		return truncateRunes(base, LibraryFolderNameMaxLen)
	}
	suffix := " (" + strconv.Itoa(n) + ")"
	keep := LibraryFolderNameMaxLen - utf8.RuneCountInString(suffix)
	return strings.TrimSpace(truncateRunes(base, keep)) + suffix
}

// libraryFolderSafeName turns free text into a valid folder name: '/' becomes '-', control
// characters go, whitespace collapses, everything is lowercased and cut to the length limit.
// "" when nothing is left.
func libraryFolderSafeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == utf8.RuneError:
			continue
		case r == '/':
			b.WriteRune('-')
		case unicode.IsControl(r):
			b.WriteRune(' ')
		default:
			b.WriteRune(r)
		}
	}
	n := strings.ToLower(strings.Join(strings.Fields(b.String()), " "))
	return strings.TrimSpace(truncateRunes(n, LibraryFolderNameMaxLen))
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max])
}

// TechCardFilingRef names what a save touched; the filing files every tech card it points at: the
// card itself, the card of a fitting, a sample or a design picture, the cards of a task (its own, its
// fitting's, its sample's). Zero fields are ignored.
type TechCardFilingRef struct {
	TechCardId      int
	FittingId       int
	SampleId        int
	TaskId          int
	DesignPictureId int
}

// TechCardFilingCounts are the numbers one filing pass changed (or, in a dry run, would change).
type TechCardFilingCounts struct {
	Cards            int
	FoldersCreated   int
	MediaFiled       int
	FilesFiled       int
	PatternsMirrored int
}

// Add sums o into c.
func (c *TechCardFilingCounts) Add(o TechCardFilingCounts) {
	c.Cards += o.Cards
	c.FoldersCreated += o.FoldersCreated
	c.MediaFiled += o.MediaFiled
	c.FilesFiled += o.FilesFiled
	c.PatternsMirrored += o.PatternsMirrored
}

// TechCardFilingCollection is one collection's line of a filing report; Collection is the folder
// name ("no collection" for cards without one).
type TechCardFilingCollection struct {
	Collection string
	TechCardFilingCounts
}

// TechCardFilingReport is FileAll's answer: totals and one line per collection, in name order.
type TechCardFilingReport struct {
	DryRun bool
	TechCardFilingCounts
	Collections []TechCardFilingCollection
}
