package admin

// Already-used values (dictionaries rework, S2): ListUsedValues offers back what was already typed
// into a group of free-text columns; RenameUsedValue rewrites one value across them. The colourway
// face interceptor at the bottom fills the read-only display name + main hex on messages that name a
// colourway only by id (production) or by base SKU (storefront).

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/dto"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/feature"
	"github.com/jekabolt/grbpwr-manager/internal/rbac"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// usedValueGroupFromPb maps the wire group; UNKNOWN and unlisted values are refused.
func usedValueGroupFromPb(g pb_admin.UsedValueGroup) (entity.UsedValueGroup, error) {
	switch g {
	case pb_admin.UsedValueGroup_USED_VALUE_GROUP_COLORWAY_COLOUR:
		return entity.UsedValueGroupColorwayColour, nil
	case pb_admin.UsedValueGroup_USED_VALUE_GROUP_MATERIAL_COLOUR:
		return entity.UsedValueGroupMaterialColour, nil
	}
	return "", status.Errorf(codes.InvalidArgument, "unknown used-value group %v", g)
}

// usedValueRecords is what a group's values live on: the rbac section of the records' own RPCs and
// the feature that gates them at the edge. Colourways are products (UpdateColorway: products:write,
// the Products feature); materials are the catalogue (ListMaterials / UpdateMaterial: tech_cards,
// the Materials feature). The right to read or rename a value is the right to read or edit the
// records that hold it — never the dictionaries section.
func usedValueRecords(g entity.UsedValueGroup) (section string, k feature.Key) {
	switch g {
	case entity.UsedValueGroupColorwayColour:
		return rbac.SectionProducts, feature.Products
	case entity.UsedValueGroupMaterialColour:
		return rbac.SectionTechCards, feature.Materials
	}
	return "", ""
}

// usedValueAccessFor is the pure rights decision. present is whether an AdminAuthz was found in
// context; a missing one FAILS CLOSED (as costingAccessFor). Super / legacy tokens pass.
func usedValueAccessFor(az authsrv.AdminAuthz, present bool, g entity.UsedValueGroup, lvl entity.AccessLevel) bool {
	section, _ := usedValueRecords(g)
	if !present || section == "" {
		return false
	}
	if az.FullAccess() {
		return true
	}
	have, ok := az.Perms[section]
	return ok && have.Covers(lvl)
}

// teamFeatureOn reports whether the team has feature k on (no workspace in context — teams mode
// off, in-process callers — means every feature is on). It is the library's check under a neutral
// name; the rule itself lives in libraryFeatureOn and is not copied here.
func teamFeatureOn(ctx context.Context, k feature.Key) bool {
	return libraryFeatureOn(ctx, k)
}

// requireUsedValueAccess is the one authority over both RPCs (rbac only allowlists them, with their
// access class): the records' section at lvl, and the records' feature on for the team.
func requireUsedValueAccess(ctx context.Context, g entity.UsedValueGroup, lvl entity.AccessLevel) error {
	az, ok := authsrv.GetAdminAuthz(ctx)
	if !usedValueAccessFor(az, ok, g, lvl) {
		section, _ := usedValueRecords(g)
		return status.Errorf(codes.PermissionDenied, "%s:%s is required for %s", section, lvl, g)
	}
	if _, k := usedValueRecords(g); !teamFeatureOn(ctx, k) {
		return status.Errorf(codes.PermissionDenied, "feature %s is off", k)
	}
	return nil
}

// ListUsedValues returns a group's already-used values folded by normalisation key (see
// entity.UsedValueKey), ranked against the optional query. Needs read on the group's records
// (requireUsedValueAccess).
func (s *Server) ListUsedValues(ctx context.Context, req *pb_admin.ListUsedValuesRequest) (*pb_admin.ListUsedValuesResponse, error) {
	group, err := usedValueGroupFromPb(req.GetGroup())
	if err != nil {
		return nil, err
	}
	if err := requireUsedValueAccess(ctx, group, entity.AccessRead); err != nil {
		return nil, err
	}
	if req.GetLimit() < 0 {
		return nil, status.Error(codes.InvalidArgument, "limit must not be negative")
	}
	values, err := s.repo.Dictionary().ListUsedValues(ctx, group, req.GetQuery(), int(req.GetLimit()))
	if err != nil {
		slog.ErrorContext(ctx, "can't list used values", slog.String("group", string(group)), slog.String("err", err.Error()))
		return nil, status.Errorf(codes.Internal, "can't list used values")
	}
	out := &pb_admin.ListUsedValuesResponse{Values: make([]*pb_admin.UsedValue, 0, len(values))}
	for _, v := range values {
		out.Values = append(out.Values, &pb_admin.UsedValue{Value: v.Value, Count: int32(v.Count), Key: v.Key})
	}
	return out, nil
}

// RenameUsedValue rewrites every stored spelling of `from` (by key) to `to` across the group's
// columns in one transaction. Needs write on the group's records (requireUsedValueAccess). Frozen
// places are left alone and counted.
func (s *Server) RenameUsedValue(ctx context.Context, req *pb_admin.RenameUsedValueRequest) (*pb_admin.RenameUsedValueResponse, error) {
	group, err := usedValueGroupFromPb(req.GetGroup())
	if err != nil {
		return nil, err
	}
	if err := requireUsedValueAccess(ctx, group, entity.AccessWrite); err != nil {
		return nil, err
	}
	if entity.UsedValueKey(req.GetFrom()) == "" {
		return nil, status.Error(codes.InvalidArgument, "from is required")
	}
	res, err := s.repo.Dictionary().RenameUsedValue(ctx, group, req.GetFrom(), req.GetTo(), authsrv.GetAdminUsername(ctx))
	switch {
	case errors.Is(err, entity.ErrUsedValueEmpty), errors.Is(err, entity.ErrUsedValueTooLong):
		return nil, status.Errorf(codes.InvalidArgument, "to: %v", err)
	case errors.Is(err, entity.ErrUsedValueGroupUnknown):
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	case err != nil:
		slog.ErrorContext(ctx, "can't rename used value", slog.String("group", string(group)), slog.String("err", err.Error()))
		return nil, status.Errorf(codes.Internal, "can't rename used value")
	}
	// product.color is what the storefront prints: redraw the renamed colourways the way a colourway
	// update does (hero + dictionary refresh, one revalidation). Materials are not on the storefront.
	if group == entity.UsedValueGroupColorwayColour && len(res.ColorwayIDs) > 0 {
		s.afterColorwaysWrite(ctx, res.ColorwayIDs)
	}
	return &pb_admin.RenameUsedValueResponse{Changed: int32(res.Changed), Skipped: int32(res.Skipped)}, nil
}

// ColorwayFacesUnary fills the output-only colourway face fields (dto.ApplyColorwayFaces) on admin
// unary responses that can carry them: production run lines/lays, material and cut plan rows and
// blockers, readiness colourways, packing spec items. Anything that is not an AdminService method
// (the storefront, auth) is returned untouched before any work. Best-effort: a failed load logs and
// returns the response without faces rather than failing a read over a label. The handler's message
// is cloned before it is touched, because a handler may hand out a shared (cached) message.
func (s *Server) ColorwayFacesUnary() grpc.UnaryServerInterceptor {
	carriers := newFaceCarrierIndex()
	adminPrefix := "/" + pb_admin.AdminService_ServiceDesc.ServiceName + "/"
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		resp, err := handler(ctx, req)
		if err != nil || resp == nil || info == nil || !strings.HasPrefix(info.FullMethod, adminPrefix) {
			return resp, err
		}
		m, ok := resp.(proto.Message)
		if !ok || !carriers.mayCarry(m.ProtoReflect().Descriptor()) {
			return resp, nil
		}
		return s.withColorwayFaces(ctx, m), nil
	}
}

// withColorwayFaces returns m, or a clone of it with the colourway faces filled.
func (s *Server) withColorwayFaces(ctx context.Context, m proto.Message) proto.Message {
	ids := dto.ColorwayFaceIDs(m)
	if len(ids) == 0 {
		return m
	}
	byID, err := s.repo.Dictionary().ColorwayFacesByID(ctx, ids)
	if err != nil {
		slog.WarnContext(ctx, "can't load colourway faces", slog.String("err", err.Error()))
		return m
	}
	if len(byID) == 0 {
		return m
	}
	out := proto.Clone(m)
	dto.ApplyColorwayFaces(out, byID)
	return out
}

// faceCarrierIndex memoises, per message type, whether any face-carrying message is reachable from
// it — so the walk and the clone only happen for responses that can hold one.
type faceCarrierIndex struct {
	mu   sync.RWMutex
	seen map[protoreflect.FullName]bool
}

func newFaceCarrierIndex() *faceCarrierIndex {
	return &faceCarrierIndex{seen: map[protoreflect.FullName]bool{}}
}

func (x *faceCarrierIndex) mayCarry(d protoreflect.MessageDescriptor) bool {
	x.mu.RLock()
	v, ok := x.seen[d.FullName()]
	x.mu.RUnlock()
	if ok {
		return v
	}
	v = dto.MessageMayCarryColorwayFace(d)
	x.mu.Lock()
	x.seen[d.FullName()] = v
	x.mu.Unlock()
	return v
}
