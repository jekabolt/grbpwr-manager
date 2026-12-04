package libraryzip

import (
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"
	"unicode"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
)

// SanitizeName makes one safe ZIP path component. It preserves Unicode but removes both path
// separators, control characters, and every traversal marker.
func SanitizeName(name, fallback string) string {
	name = strings.TrimSpace(name)
	var b strings.Builder
	for _, r := range name {
		switch {
		case r == '/' || r == '\\' || unicode.IsControl(r):
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	name = b.String()
	for strings.Contains(name, "..") {
		name = strings.ReplaceAll(name, "..", "_")
	}
	if name == "" || name == "." {
		name = fallback
	}
	return name
}

type nameSet map[string]int

// DeduplicateName reserves name and adds " (N)" before its extension on repeats.
func DeduplicateName(name string, used nameSet) string {
	used[name]++
	if used[name] == 1 {
		return name
	}
	ext := path.Ext(name)
	base := strings.TrimSuffix(name, ext)
	if base == "" { // .env is a name, not an empty basename plus extension.
		ext, base = "", name
	}
	for n := used[name]; ; n++ {
		candidate := fmt.Sprintf("%s (%d)%s", base, n, ext)
		if used[candidate] == 0 {
			used[candidate] = 1
			used[name] = n
			return candidate
		}
	}
}

type PlannedFolder struct {
	Folder entity.LibraryFolder
	Path   string
}

type PlannedObject struct {
	Object entity.LibraryFolderZipObject
	Path   string
}

type Plan struct {
	Folders []PlannedFolder
	Objects []PlannedObject
}

func objectName(o entity.LibraryFolderZipObject) string {
	if strings.TrimSpace(o.Name) != "" {
		return o.Name
	}
	name := ""
	if o.Source == entity.LibrarySourceMedia {
		if u, err := url.Parse(o.Object); err == nil {
			name, _ = url.PathUnescape(path.Base(u.Path))
		}
	} else {
		name = path.Base(strings.ReplaceAll(o.Object, "\\", "/"))
	}
	return name
}

// PlanEntries makes deterministic relative ZIP paths. Folder and object names share one namespace
// per directory, so a file cannot shadow a child folder after sanitisation.
func PlanEntries(snapshot *entity.LibraryFolderZip) Plan {
	if snapshot == nil {
		return Plan{}
	}
	children := map[int][]entity.LibraryFolder{}
	for _, folder := range snapshot.Folders {
		if folder.Id == snapshot.Root.Id {
			continue
		}
		children[int(folder.ParentId.Int64)] = append(children[int(folder.ParentId.Int64)], folder)
	}
	objects := map[int][]entity.LibraryFolderZipObject{}
	for _, object := range snapshot.Objects {
		objects[object.FolderId] = append(objects[object.FolderId], object)
	}
	for parent := range children {
		slices.SortFunc(children[parent], func(a, b entity.LibraryFolder) int {
			if c := strings.Compare(a.Name, b.Name); c != 0 {
				return c
			}
			return a.Id - b.Id
		})
	}
	for folderID := range objects {
		slices.SortFunc(objects[folderID], func(a, b entity.LibraryFolderZipObject) int {
			if c := strings.Compare(objectName(a), objectName(b)); c != 0 {
				return c
			}
			if a.Source != b.Source {
				return int(a.Source - b.Source)
			}
			return a.Id - b.Id
		})
	}

	var out Plan
	seen := map[int]bool{}
	var walk func(int, string)
	walk = func(folderID int, prefix string) {
		if seen[folderID] {
			return
		}
		seen[folderID] = true
		used := nameSet{}
		for _, folder := range children[folderID] {
			name := DeduplicateName(SanitizeName(folder.Name, fmt.Sprintf("folder-%d", folder.Id)), used)
			folderPath := prefix + name + "/"
			out.Folders = append(out.Folders, PlannedFolder{Folder: folder, Path: folderPath})
			walk(folder.Id, folderPath)
		}
		for _, object := range objects[folderID] {
			fallback := fmt.Sprintf("file-%d", object.Id)
			name := DeduplicateName(SanitizeName(objectName(object), fallback), used)
			out.Objects = append(out.Objects, PlannedObject{Object: object, Path: prefix + name})
		}
	}
	walk(snapshot.Root.Id, "")
	return out
}
