package entity

import (
	"slices"
	"strings"
)

// LibraryFileType is the file-type axis of the unified library filter (admin.LibraryFileType). It is
// additive to LibraryKind: kinds keep their filter and facet, types are a second, finer axis the
// toolbar filters by. The zero value is "unspecified".
type LibraryFileType int

const (
	LibraryFileTypeUnspecified LibraryFileType = iota
	LibraryFileTypeImage
	LibraryFileTypeVideo
	LibraryFileTypePdf
	LibraryFileTypeNote
	LibraryFileTypeTable
	LibraryFileTypeArchive
	LibraryFileTypeDxf
	LibraryFileTypeOther
)

// The SQL values of the type CASEs (query.go mediaTypeSQL / fileTypeSQL).
const (
	LibraryFileTypeValueImage   = "image"
	LibraryFileTypeValueVideo   = "video"
	LibraryFileTypeValuePdf     = "pdf"
	LibraryFileTypeValueNote    = "note"
	LibraryFileTypeValueTable   = "table"
	LibraryFileTypeValueArchive = "archive"
	LibraryFileTypeValueDxf     = "dxf"
	LibraryFileTypeValueOther   = "other"
)

// LibraryFileTypes is every specified type in display order (the facet's order).
var LibraryFileTypes = []LibraryFileType{
	LibraryFileTypeImage, LibraryFileTypeVideo, LibraryFileTypePdf, LibraryFileTypeNote,
	LibraryFileTypeTable, LibraryFileTypeArchive, LibraryFileTypeDxf, LibraryFileTypeOther,
}

// String is the SQL value of the type ("" for unspecified).
func (t LibraryFileType) String() string {
	switch t {
	case LibraryFileTypeImage:
		return LibraryFileTypeValueImage
	case LibraryFileTypeVideo:
		return LibraryFileTypeValueVideo
	case LibraryFileTypePdf:
		return LibraryFileTypeValuePdf
	case LibraryFileTypeNote:
		return LibraryFileTypeValueNote
	case LibraryFileTypeTable:
		return LibraryFileTypeValueTable
	case LibraryFileTypeArchive:
		return LibraryFileTypeValueArchive
	case LibraryFileTypeDxf:
		return LibraryFileTypeValueDxf
	case LibraryFileTypeOther:
		return LibraryFileTypeValueOther
	default:
		return ""
	}
}

// LibraryFileTypeFromValue parses the SQL value; anything unknown is unspecified.
func LibraryFileTypeFromValue(v string) LibraryFileType {
	for _, t := range LibraryFileTypes {
		if t.String() == v {
			return t
		}
	}
	return LibraryFileTypeUnspecified
}

// MediaFileTypeOf maps a media row's kind to its type: image and vector are images, a video is a
// video, a 3D model is "other". The SQL twin is mediaTypeSQL (store/library/query.go).
func MediaFileTypeOf(k LibraryKind) LibraryFileType {
	switch k {
	case LibraryKindVideo:
		return LibraryFileTypeVideo
	case LibraryKindModel:
		return LibraryFileTypeOther
	default:
		return LibraryFileTypeImage
	}
}

// The content-type and extension lists of FileTypeOf. The SQL twin (store/library/query.go
// fileTypeSQL) is built from these same slices, in the same order of cases, so the two cannot drift;
// TestLibraryFileTypeMatchesGo pins them on real rows.
var (
	FileTypeDxfContentTypes   = []string{"image/vnd.dxf", "image/x-dxf", "application/dxf", "application/x-dxf"}
	FileTypePdfContentTypes   = []string{"application/pdf"}
	FileTypeNoteContentTypes  = []string{"text/markdown", "text/x-markdown"}
	FileTypeTableContentTypes = []string{
		"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		"application/vnd.ms-excel",
		"text/csv",
		"application/csv",
		"application/vnd.oasis.opendocument.spreadsheet",
		"application/vnd.apple.numbers",
		"application/x-iwork-numbers-sffnumbers",
	}
	FileTypeArchiveContentTypes = []string{
		"application/zip", "application/x-zip-compressed", "application/x-zip",
		"application/vnd.rar", "application/x-rar-compressed", "application/x-rar",
		"application/x-7z-compressed",
		"application/gzip", "application/x-gzip",
		"application/x-tar", "application/x-gtar",
	}
	// FileTypeGenericContentTypes say nothing about the file (a browser that did not know the type,
	// or a .md uploaded as plain text); for them the file name's extension decides.
	FileTypeGenericContentTypes = []string{"", "application/octet-stream", "binary/octet-stream", "text/plain"}

	FileTypeDxfExts     = []string{"dxf", "rul"}
	FileTypePdfExts     = []string{"pdf"}
	FileTypeNoteExts    = []string{"md", "markdown"}
	FileTypeTableExts   = []string{"xlsx", "xls", "csv", "ods", "numbers"}
	FileTypeArchiveExts = []string{"zip", "rar", "7z", "gz", "tgz", "tar"}
	FileTypeImageExts   = []string{"jpg", "jpeg", "png", "gif", "webp", "heic", "heif", "avif", "svg"}
	FileTypeVideoExts   = []string{"mp4", "webm", "mov"}
)

// FileTypeRule is one case of FileTypeOf: a type and the content types (exact, or a "x/" prefix) or
// extensions that give it. Rules run in order; the first match wins.
type FileTypeRule struct {
	Type         LibraryFileType
	ContentTypes []string // exact normalized content types
	Prefix       string   // a content-type prefix such as "image/"; "" = none
	Exts         []string // extensions, only when the content type is generic
}

// FileTypeRules is the ordered case list shared by FileTypeOf and its SQL twin.
var FileTypeRules = []FileTypeRule{
	{Type: LibraryFileTypeDxf, ContentTypes: FileTypeDxfContentTypes},
	{Type: LibraryFileTypePdf, ContentTypes: FileTypePdfContentTypes},
	{Type: LibraryFileTypeNote, ContentTypes: FileTypeNoteContentTypes},
	{Type: LibraryFileTypeTable, ContentTypes: FileTypeTableContentTypes},
	{Type: LibraryFileTypeArchive, ContentTypes: FileTypeArchiveContentTypes},
	{Type: LibraryFileTypeImage, Prefix: "image/"},
	{Type: LibraryFileTypeVideo, Prefix: "video/"},
	{Type: LibraryFileTypeDxf, Exts: FileTypeDxfExts},
	{Type: LibraryFileTypePdf, Exts: FileTypePdfExts},
	{Type: LibraryFileTypeNote, Exts: FileTypeNoteExts},
	{Type: LibraryFileTypeTable, Exts: FileTypeTableExts},
	{Type: LibraryFileTypeArchive, Exts: FileTypeArchiveExts},
	{Type: LibraryFileTypeImage, Exts: FileTypeImageExts},
	{Type: LibraryFileTypeVideo, Exts: FileTypeVideoExts},
}

// FileTypeOf maps a library file to its type by content type, the name's extension deciding only
// when the content type is generic (FileTypeGenericContentTypes). Anything unmatched is "other"
// (html, docx, glb, txt…).
func FileTypeOf(contentType, fileName string) LibraryFileType {
	ct := normContentType(contentType)
	generic := slices.Contains(FileTypeGenericContentTypes, ct)
	ext := lastExt(fileName)
	for _, r := range FileTypeRules {
		switch {
		case len(r.ContentTypes) > 0:
			if slices.Contains(r.ContentTypes, ct) {
				return r.Type
			}
		case r.Prefix != "":
			if strings.HasPrefix(ct, r.Prefix) {
				return r.Type
			}
		case len(r.Exts) > 0:
			if generic && slices.Contains(r.Exts, ext) {
				return r.Type
			}
		}
	}
	return LibraryFileTypeOther
}
