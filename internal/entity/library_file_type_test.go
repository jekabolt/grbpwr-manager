package entity

import "testing"

func TestFileTypeOf(t *testing.T) {
	cases := []struct {
		ct, name string
		want     LibraryFileType
	}{
		{"image/vnd.dxf", "a.dxf", LibraryFileTypeDxf},
		{"application/dxf", "a", LibraryFileTypeDxf},
		{"application/octet-stream", "jacket.RUL", LibraryFileTypeDxf},
		{"", "jacket.rul", LibraryFileTypeDxf},
		{"application/octet-stream", "Pattern.DXF", LibraryFileTypeDxf},
		{"application/pdf", "a.pdf", LibraryFileTypePdf},
		{"", "scan.pdf", LibraryFileTypePdf},
		{"text/markdown", "note.md", LibraryFileTypeNote},
		{"TEXT/X-MARKDOWN; charset=utf-8", "x", LibraryFileTypeNote},
		{"text/plain", "readme.md", LibraryFileTypeNote},
		{"text/plain", "readme.txt", LibraryFileTypeOther},
		{"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", "a.xlsx", LibraryFileTypeTable},
		{"application/vnd.ms-excel", "a.xls", LibraryFileTypeTable},
		{"text/csv", "a.csv", LibraryFileTypeTable},
		{"application/octet-stream", "budget.numbers", LibraryFileTypeTable},
		{"application/vnd.oasis.opendocument.spreadsheet", "a.ods", LibraryFileTypeTable},
		{"application/zip", "a.zip", LibraryFileTypeArchive},
		{"application/x-zip-compressed", "a.zip", LibraryFileTypeArchive},
		{"application/x-7z-compressed", "a.7z", LibraryFileTypeArchive},
		{"application/gzip", "a.gz", LibraryFileTypeArchive},
		{"application/octet-stream", "a.rar", LibraryFileTypeArchive},
		{"image/png", "a.png", LibraryFileTypeImage},
		{"image/svg+xml", "a.svg", LibraryFileTypeImage},
		{"application/octet-stream", "a.HEIC", LibraryFileTypeImage},
		{"video/mp4", "a.mp4", LibraryFileTypeVideo},
		{"", "clip.mov", LibraryFileTypeVideo},
		{"text/html", "a.html", LibraryFileTypeOther},
		{"application/vnd.openxmlformats-officedocument.wordprocessingml.document", "a.docx", LibraryFileTypeOther},
		{"model/gltf-binary", "a.glb", LibraryFileTypeOther},
		{"application/octet-stream", "noext", LibraryFileTypeOther},
		{"application/octet-stream", "trailing.", LibraryFileTypeOther},
		// The content type wins over the extension when it is specific.
		{"application/pdf", "mislabelled.zip", LibraryFileTypePdf},
		{"application/json", "data.csv", LibraryFileTypeOther},
	}
	for _, c := range cases {
		if got := FileTypeOf(c.ct, c.name); got != c.want {
			t.Errorf("FileTypeOf(%q, %q) = %v, want %v", c.ct, c.name, got, c.want)
		}
	}
}

func TestMediaFileTypeOf(t *testing.T) {
	for k, want := range map[LibraryKind]LibraryFileType{
		LibraryKindImage:  LibraryFileTypeImage,
		LibraryKindVector: LibraryFileTypeImage,
		LibraryKindVideo:  LibraryFileTypeVideo,
		LibraryKindModel:  LibraryFileTypeOther,
	} {
		if got := MediaFileTypeOf(k); got != want {
			t.Errorf("MediaFileTypeOf(%v) = %v, want %v", k, got, want)
		}
	}
}

func TestLibraryFileTypeValues(t *testing.T) {
	seen := map[string]bool{}
	for _, ft := range LibraryFileTypes {
		v := ft.String()
		if v == "" || seen[v] {
			t.Fatalf("type %d: value %q empty or duplicate", ft, v)
		}
		seen[v] = true
		if LibraryFileTypeFromValue(v) != ft {
			t.Errorf("value %q does not round-trip", v)
		}
	}
	if LibraryFileTypeFromValue("nope") != LibraryFileTypeUnspecified || LibraryFileTypeUnspecified.String() != "" {
		t.Error("unknown must be unspecified")
	}
}
