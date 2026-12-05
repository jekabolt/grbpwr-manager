package entity

import (
	"database/sql"
	"strings"
	"time"
)

// A library folder shared like a file (0495). Levels are team | link only: `people` would hide the
// folder inside the team, a visibility rule folders do not have. The link mechanics are the file's
// (LibraryFilePublicAccess): the token carries the epoch, epoch + 1 kills every link issued so far,
// revoked_at is stamped when the folder leaves `link`, and coming back to `link` reissues.

// LibraryFolderAccessLevel is the folder's level, an ENUM('team','link') column.
type LibraryFolderAccessLevel string

const (
	LibraryFolderAccessTeam LibraryFolderAccessLevel = "team"
	LibraryFolderAccessLink LibraryFolderAccessLevel = "link"
)

// LibraryFolderPublicAccess is the one public link row of a folder (library_folder_public_access).
type LibraryFolderPublicAccess struct {
	FolderId     int          `db:"folder_id"`
	Epoch        int          `db:"epoch"`
	ExpiresAt    sql.NullTime `db:"expires_at"`
	RevokedAt    sql.NullTime `db:"revoked_at"`
	LastAccessAt sql.NullTime `db:"last_access_at"`
	AccessCount  int64        `db:"access_count"`
	SharedBy     string       `db:"shared_by"`
	SharedAt     sql.NullTime `db:"shared_at"`
	CreatedAt    time.Time    `db:"created_at"`
	UpdatedAt    time.Time    `db:"updated_at"`
}

// LibraryFolderAccess is the folder's whole access state.
type LibraryFolderAccess struct {
	FolderId int
	Level    LibraryFolderAccessLevel
	Link     *LibraryFolderPublicAccess // nil when the folder has never been shared by link
}

// SharedLibraryFolder is a folder open by link on the shared screen.
type SharedLibraryFolder struct {
	Folder    LibraryFolder
	Link      LibraryFolderPublicAccess
	FileCount int
}

// LibraryFolderLinkTarget is what a folder token resolves to: the folder row's level and the link
// row's kill switches, nothing else.
type LibraryFolderLinkTarget struct {
	FolderId    int                      `db:"id"`
	Name        string                   `db:"name"`
	AccessLevel LibraryFolderAccessLevel `db:"access_level"`
	Epoch       int                      `db:"epoch"`
	ExpiresAt   sql.NullTime             `db:"expires_at"`
	RevokedAt   sql.NullTime             `db:"revoked_at"`
}

// LibraryFolderPublicItem is one row of the public folder page: a library file or a photo somewhere
// in the folder's subtree. Path is the subfolder path relative to the shared folder ("" = the folder
// itself, "a/b" = two levels down).
type LibraryFolderPublicItem struct {
	Source      LibrarySource
	Id          int
	FileName    string
	ContentType string
	SizeBytes   int64
	Path        string
	// HasPreview: a library file with a rendered preview image (the page draws it on the tile).
	HasPreview bool
}

// LibraryFolderPublicMedia is a photo resolved through a folder link: the stored url is read from
// the media row only, never from a request.
type LibraryFolderPublicMedia struct {
	Id        int    `db:"id"`
	FileName  string `db:"name"`
	StoredURL string `db:"full_size"`
	SizeBytes int64  `db:"size_bytes"`
	// ThumbURL is the stored thumbnail of the photo ("" when the row has none): the tile preview.
	ThumbURL string `db:"thumbnail"`
}

// MediaContentType is the content type a library photo is served under on a folder link: decided on
// the extension of its stored object, then of its name; application/octet-stream when neither says.
func MediaContentType(name, storedURL string) string {
	for _, u := range []string{storedURL, name} {
		if i := strings.IndexAny(u, "?#"); i >= 0 {
			u = u[:i]
		}
		dot := strings.LastIndexByte(u, '.')
		if dot < 0 || dot == len(u)-1 {
			continue
		}
		switch strings.ToLower(u[dot+1:]) {
		case "webp":
			return "image/webp"
		case "jpg", "jpeg":
			return "image/jpeg"
		case "png":
			return "image/png"
		case "gif":
			return "image/gif"
		case "avif":
			return "image/avif"
		case "heic":
			return "image/heic"
		case "svg":
			return "image/svg+xml"
		case "mp4":
			return "video/mp4"
		case "webm":
			return "video/webm"
		case "glb":
			return "model/gltf-binary"
		}
	}
	return "application/octet-stream"
}
