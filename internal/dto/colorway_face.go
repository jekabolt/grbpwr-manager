package dto

import (
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Colourway faces on admin read messages that name a colourway by id but not by its display name and
// main colour. A message takes part when it declares BOTH colorway_display_name and colorway_main_hex
// (strings) and is keyed by colorway_id, else product_id — the production run lines, lays,
// material/cut plan rows and blockers, readiness colourways, packing spec items.
//
// The walk is by field NAME so a future message opts in by declaring the two fields, with no second
// list to keep in sync. Values come from one loader (storeutil.ColorwayFacesByID) and one rule
// (entity.ColorwayMainHex). Face fields are output-only; existing values are overwritten.
//
// Not here: AdminColorwayRef (filled by the tech-card read itself) and frontend.StorefrontColorway
// (display_name filled by its builders from the row they already hold).

type faceTarget struct {
	m    protoreflect.Message
	id   int
	name protoreflect.FieldDescriptor
	hex  protoreflect.FieldDescriptor
}

func singleString(fields protoreflect.FieldDescriptors, n protoreflect.Name) protoreflect.FieldDescriptor {
	fd := fields.ByName(n)
	if fd == nil || fd.Kind() != protoreflect.StringKind || fd.IsList() || fd.IsMap() {
		return nil
	}
	return fd
}

// isFaceCarrier reports whether messages of type d declare the face fields and a key.
func isFaceCarrier(d protoreflect.MessageDescriptor) bool {
	fields := d.Fields()
	return singleString(fields, "colorway_display_name") != nil &&
		singleString(fields, "colorway_main_hex") != nil &&
		(fields.ByName("colorway_id") != nil || fields.ByName("product_id") != nil)
}

// MessageMayCarryColorwayFace reports whether a face-carrying message is reachable from type d
// (through message fields, lists and map values). Pure descriptor walk; callers memoise it.
func MessageMayCarryColorwayFace(d protoreflect.MessageDescriptor) bool {
	return mayCarryFace(d, map[protoreflect.FullName]bool{})
}

func mayCarryFace(d protoreflect.MessageDescriptor, visiting map[protoreflect.FullName]bool) bool {
	if visiting[d.FullName()] {
		return false
	}
	visiting[d.FullName()] = true
	if isFaceCarrier(d) {
		return true
	}
	fields := d.Fields()
	for i := 0; i < fields.Len(); i++ {
		fd := fields.Get(i)
		var md protoreflect.MessageDescriptor
		switch {
		case fd.IsMap():
			if fd.MapValue().Kind() == protoreflect.MessageKind {
				md = fd.MapValue().Message()
			}
		case fd.Kind() == protoreflect.MessageKind || fd.Kind() == protoreflect.GroupKind:
			md = fd.Message()
		}
		if md != nil && mayCarryFace(md, visiting) {
			return true
		}
	}
	return false
}

// faceTargetOf returns the face target of m, ok=false when m is not a carrier.
func faceTargetOf(m protoreflect.Message) (faceTarget, bool) {
	fields := m.Descriptor().Fields()
	name, hex := singleString(fields, "colorway_display_name"), singleString(fields, "colorway_main_hex")
	if name == nil || hex == nil {
		return faceTarget{}, false
	}
	t := faceTarget{m: m, name: name, hex: hex}
	for _, key := range []protoreflect.Name{"colorway_id", "product_id"} {
		fd := fields.ByName(key)
		if fd == nil || fd.IsList() || fd.IsMap() {
			continue
		}
		switch fd.Kind() {
		case protoreflect.Int32Kind, protoreflect.Int64Kind, protoreflect.Sint32Kind, protoreflect.Sint64Kind:
			if id := int(m.Get(fd).Int()); id > 0 {
				t.id = id
				return t, true
			}
		}
	}
	return t, true
}

// walkFaceTargets visits every set message reachable from root (fields, lists, map values).
func walkFaceTargets(root protoreflect.Message, visit func(faceTarget)) {
	if !root.IsValid() {
		return
	}
	if t, ok := faceTargetOf(root); ok {
		visit(t)
	}
	root.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if fd.Kind() != protoreflect.MessageKind && fd.Kind() != protoreflect.GroupKind {
			return true // a map field's kind is the entry message, so maps pass here
		}
		switch {
		case fd.IsMap():
			if fd.MapValue().Kind() == protoreflect.MessageKind {
				v.Map().Range(func(_ protoreflect.MapKey, mv protoreflect.Value) bool {
					walkFaceTargets(mv.Message(), visit)
					return true
				})
			}
		case fd.IsList():
			l := v.List()
			for i := 0; i < l.Len(); i++ {
				walkFaceTargets(l.Get(i).Message(), visit)
			}
		default:
			walkFaceTargets(v.Message(), visit)
		}
		return true
	})
}

// ColorwayFaceIDs lists the colourway ids of every face-carrying message in msg.
func ColorwayFaceIDs(msg proto.Message) []int {
	if msg == nil {
		return nil
	}
	var ids []int
	walkFaceTargets(msg.ProtoReflect(), func(t faceTarget) {
		if t.id > 0 {
			ids = append(ids, t.id)
		}
	})
	return ids
}

// ApplyColorwayFaces fills every face-carrying message in msg from faces.
func ApplyColorwayFaces(msg proto.Message, faces map[int]entity.ColorwayFace) {
	if msg == nil || len(faces) == 0 {
		return
	}
	walkFaceTargets(msg.ProtoReflect(), func(t faceTarget) {
		if f, ok := faces[t.id]; ok {
			t.m.Set(t.name, protoreflect.ValueOfString(f.DisplayName))
			t.m.Set(t.hex, protoreflect.ValueOfString(f.MainHex))
		}
	})
}
