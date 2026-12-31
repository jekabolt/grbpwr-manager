package admin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"unicode/utf8"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/bucket"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// SetPatternProjectRevisionLimit configures retained immutable payload revisions. Invalid or absent
// values use the documented default; an excessive value is bounded to keep list/read costs finite.
func (s *Server) SetPatternProjectRevisionLimit(limit int) {
	if limit <= 0 {
		limit = entity.PatternProjectDefaultRevisions
	}
	if limit > entity.PatternProjectMaxRevisions {
		limit = entity.PatternProjectMaxRevisions
	}
	s.patternProjectRevisionLimit = limit
}

func mintPatternProjectID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("read randomness for pattern project id: %w", err)
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw[:]), nil
}

func validPatternProjectID(id string) bool {
	if len(id) != 26 {
		return false
	}
	for _, r := range id {
		if (r < 'A' || r > 'Z') && (r < '2' || r > '7') {
			return false
		}
	}
	return true
}

func validatePatternProjectTitle(title string) (string, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return "", status.Error(codes.InvalidArgument, "title is required")
	}
	if !utf8.ValidString(title) || len(title) > 255 {
		return "", status.Error(codes.InvalidArgument, "title is too long")
	}
	return title, nil
}

func validatePatternProjectPayload(format, claimedSHA string, payload []byte) (string, error) {
	if format != entity.PatternProjectFormatLekaloShirtV1 {
		return "", status.Errorf(codes.InvalidArgument, "unknown pattern project format %q", format)
	}
	if len(payload) == 0 {
		return "", status.Error(codes.InvalidArgument, "payload is required")
	}
	if len(payload) > entity.PatternProjectMaxPayloadBytes {
		return "", status.Errorf(codes.ResourceExhausted, "pattern project exceeds %d bytes", entity.PatternProjectMaxPayloadBytes)
	}
	decoded, err := hex.DecodeString(claimedSHA)
	if err != nil || len(decoded) != sha256.Size || claimedSHA != strings.ToLower(claimedSHA) {
		return "", status.Error(codes.InvalidArgument, "payload_sha256 must be lower-case SHA-256")
	}
	sum := sha256.Sum256(payload)
	actual := hex.EncodeToString(sum[:])
	if actual != claimedSHA {
		return "", status.Error(codes.InvalidArgument, "payload_sha256 does not match payload")
	}
	return actual, nil
}

func patternProjectToPB(project entity.PatternProject) *pb_admin.PatternProject {
	techCardID := int32(0)
	if project.TechCardID.Valid {
		techCardID = int32(project.TechCardID.Int64)
	}
	return &pb_admin.PatternProject{
		Id: project.ID, Title: project.Title, TechCardId: techCardID, Format: project.Format,
		PayloadSha256: project.PayloadSHA256, PayloadSize: project.PayloadSize,
		CurrentRevision: project.CurrentRevision, LockVersion: project.LockVersion,
		CreatedBy: project.CreatedBy, CreatedAt: timestamppb.New(project.CreatedAt),
		UpdatedBy: project.UpdatedBy, UpdatedAt: timestamppb.New(project.UpdatedAt),
	}
}

func patternProjectRevisionToPB(revision entity.PatternProjectRevision) *pb_admin.PatternProjectRevision {
	return &pb_admin.PatternProjectRevision{
		Revision: revision.Revision, PayloadSha256: revision.PayloadSHA256,
		PayloadSize: revision.PayloadSize, Author: revision.Author,
		CreatedAt: timestamppb.New(revision.CreatedAt),
	}
}

func patternProjectError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return status.Error(codes.NotFound, "pattern project not found")
	case errors.Is(err, entity.ErrPatternProjectTechCardNotFound):
		return status.Error(codes.NotFound, "tech card not found")
	case errors.Is(err, entity.ErrPatternProjectConflict):
		var conflict *entity.PatternProjectConflictError
		if errors.As(err, &conflict) {
			return status.Errorf(codes.Aborted, "pattern project conflict: live lock_version is %d", conflict.LiveVersion)
		}
		return status.Error(codes.Aborted, "pattern project conflict")
	default:
		return status.Error(codes.Internal, "pattern project operation failed")
	}
}

func (s *Server) patternProjectObjectsRequired() error {
	if s.patternProjectObjects == nil {
		return status.Error(codes.FailedPrecondition, "pattern project storage is not configured")
	}
	return nil
}

func (s *Server) cleanupPatternProjectObjects(ctx context.Context, keys ...string) {
	if s.patternProjectObjects == nil || len(keys) == 0 {
		return
	}
	if err := s.patternProjectObjects.RemovePatternProjectObjects(ctx, keys...); err != nil {
		slog.Default().ErrorContext(ctx, "can't remove pattern project objects",
			slog.Int("objects", len(keys)), slog.String("err", err.Error()))
	}
}

func (s *Server) ListPatternProjects(ctx context.Context, req *pb_admin.ListPatternProjectsRequest) (*pb_admin.ListPatternProjectsResponse, error) {
	if req.GetTechCardId() < 0 {
		return nil, status.Error(codes.InvalidArgument, "tech_card_id must not be negative")
	}
	limit, offset := clampPagination(int(req.GetLimit()), int(req.GetOffset()))
	projects, err := s.repo.PatternProjects().ListPatternProjects(ctx, int(req.GetTechCardId()), limit, offset)
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't list pattern projects", slog.String("err", err.Error()))
		return nil, patternProjectError(err)
	}
	response := &pb_admin.ListPatternProjectsResponse{Projects: make([]*pb_admin.PatternProject, 0, len(projects))}
	for _, project := range projects {
		response.Projects = append(response.Projects, patternProjectToPB(project))
	}
	return response, nil
}

func (s *Server) GetPatternProject(ctx context.Context, req *pb_admin.GetPatternProjectRequest) (*pb_admin.GetPatternProjectResponse, error) {
	if !validPatternProjectID(req.GetId()) {
		return nil, status.Error(codes.InvalidArgument, "invalid pattern project id")
	}
	if err := s.patternProjectObjectsRequired(); err != nil {
		return nil, err
	}
	document, err := s.repo.PatternProjects().GetPatternProject(ctx, req.GetId(), req.GetRevision())
	if err != nil {
		return nil, patternProjectError(err)
	}
	payload, err := s.patternProjectObjects.GetPatternProjectObject(ctx, document.Revision.PayloadObjectKey)
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't read pattern project payload",
			slog.String("project_id", req.GetId()), slog.Uint64("revision", uint64(document.Revision.Revision)),
			slog.String("err", err.Error()))
		if errors.Is(err, bucket.ErrPatternProjectObjectTooLarge) {
			return nil, status.Error(codes.ResourceExhausted, "stored pattern project is too large")
		}
		return nil, status.Error(codes.Internal, "pattern project payload could not be read")
	}
	sum := sha256.Sum256(payload)
	if uint64(len(payload)) != document.Revision.PayloadSize || hex.EncodeToString(sum[:]) != document.Revision.PayloadSHA256 {
		slog.Default().ErrorContext(ctx, "pattern project payload integrity check failed",
			slog.String("project_id", req.GetId()), slog.Uint64("revision", uint64(document.Revision.Revision)))
		return nil, status.Error(codes.DataLoss, "pattern project payload failed integrity check")
	}
	return &pb_admin.GetPatternProjectResponse{
		Project: patternProjectToPB(document.Project), Revision: patternProjectRevisionToPB(document.Revision), Payload: payload,
	}, nil
}

func (s *Server) SavePatternProject(ctx context.Context, req *pb_admin.SavePatternProjectRequest) (*pb_admin.SavePatternProjectResponse, error) {
	if err := s.patternProjectObjectsRequired(); err != nil {
		return nil, err
	}
	title, err := validatePatternProjectTitle(req.GetTitle())
	if err != nil {
		return nil, err
	}
	sha, err := validatePatternProjectPayload(req.GetFormat(), req.GetPayloadSha256(), req.GetPayload())
	if err != nil {
		return nil, err
	}
	projectID := req.GetProjectId()
	if projectID == "" {
		if req.GetExpectedLockVersion() != 0 {
			return nil, status.Error(codes.InvalidArgument, "new project expected_lock_version must be zero")
		}
		// Still an INSERT guarded by the primary key. Never convert a repeated
		// creation into an update, not even when its content is identical.
		projectID = req.GetCreationId()
		if projectID == "" {
			projectID, err = mintPatternProjectID()
			if err != nil {
				return nil, status.Error(codes.Internal, "pattern project id could not be created")
			}
		} else if !validPatternProjectID(projectID) {
			return nil, status.Error(codes.InvalidArgument, "invalid creation_id")
		}
	} else {
		if req.GetCreationId() != "" {
			return nil, status.Error(codes.InvalidArgument, "creation_id is only valid on create")
		}
		if !validPatternProjectID(projectID) {
			return nil, status.Error(codes.InvalidArgument, "invalid pattern project id")
		}
		if req.GetExpectedLockVersion() == 0 {
			return nil, status.Error(codes.InvalidArgument, "expected_lock_version is required")
		}
	}
	if req.GetTechCardId() < 0 {
		return nil, status.Error(codes.InvalidArgument, "tech_card_id must not be negative")
	}

	objectKey, err := s.patternProjectObjects.UploadPatternProjectObject(ctx, projectID, req.GetPayload())
	if err != nil {
		if errors.Is(err, bucket.ErrStorageFull) || errors.Is(err, bucket.ErrPatternProjectObjectTooLarge) {
			return nil, status.Error(codes.ResourceExhausted, "pattern project storage limit reached")
		}
		slog.Default().ErrorContext(ctx, "can't upload pattern project",
			slog.String("project_id", projectID), slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "pattern project payload could not be stored")
	}
	techCardID := sql.NullInt64{}
	if req.GetProjectId() == "" && req.GetTechCardId() > 0 {
		techCardID = sql.NullInt64{Int64: int64(req.GetTechCardId()), Valid: true}
	}
	limit := s.patternProjectRevisionLimit
	if limit <= 0 {
		limit = entity.PatternProjectDefaultRevisions
	}
	project, pruned, err := s.repo.PatternProjects().SavePatternProject(ctx, entity.PatternProjectSave{
		ID: projectID, Title: title, TechCardID: techCardID, Format: req.GetFormat(),
		PayloadObjectKey: objectKey, PayloadSHA256: sha, PayloadSize: uint64(len(req.GetPayload())),
		ExpectedLockVersion: req.GetExpectedLockVersion(), Actor: authsrv.GetAdminUsername(ctx),
	}, limit)
	if err != nil {
		s.cleanupPatternProjectObjects(ctx, objectKey)
		if req.GetCreationId() != "" && s.repo.IsErrUniqueViolation(err) {
			// A repeated create can only acknowledge the exact first write.
			// The attempted upload has its own immutable key, already removed.
			doc, readErr := s.repo.PatternProjects().GetPatternProject(ctx, projectID, 0)
			if readErr != nil {
				if errors.Is(readErr, sql.ErrNoRows) {
					return nil, patternProjectError(entity.ErrPatternProjectConflict)
				}
				return nil, patternProjectError(readErr)
			}
			old := doc.Project
			if old.ID != projectID || old.CurrentRevision != 1 || old.LockVersion != 1 || old.CreatedBy == "" ||
				old.CreatedBy != authsrv.GetAdminUsername(ctx) || old.Title != title ||
				old.Format != req.GetFormat() || old.TechCardID != techCardID ||
				old.PayloadSHA256 != sha || old.PayloadSize != uint64(len(req.GetPayload())) {
				return nil, patternProjectError(entity.ErrPatternProjectConflict)
			}
			return &pb_admin.SavePatternProjectResponse{Project: patternProjectToPB(old)}, nil
		}
		return nil, patternProjectError(err)
	}
	s.cleanupPatternProjectObjects(ctx, pruned...)
	return &pb_admin.SavePatternProjectResponse{Project: patternProjectToPB(*project)}, nil
}

func (s *Server) ListPatternProjectRevisions(ctx context.Context, req *pb_admin.ListPatternProjectRevisionsRequest) (*pb_admin.ListPatternProjectRevisionsResponse, error) {
	if !validPatternProjectID(req.GetId()) {
		return nil, status.Error(codes.InvalidArgument, "invalid pattern project id")
	}
	revisions, err := s.repo.PatternProjects().ListPatternProjectRevisions(ctx, req.GetId())
	if err != nil {
		return nil, patternProjectError(err)
	}
	response := &pb_admin.ListPatternProjectRevisionsResponse{Revisions: make([]*pb_admin.PatternProjectRevision, 0, len(revisions))}
	for _, revision := range revisions {
		response.Revisions = append(response.Revisions, patternProjectRevisionToPB(revision))
	}
	return response, nil
}

func validatePatternProjectMutation(id string, expected uint64) error {
	if !validPatternProjectID(id) {
		return status.Error(codes.InvalidArgument, "invalid pattern project id")
	}
	if expected == 0 {
		return status.Error(codes.InvalidArgument, "expected_lock_version is required")
	}
	return nil
}

func (s *Server) AttachPatternProject(ctx context.Context, req *pb_admin.AttachPatternProjectRequest) (*pb_admin.AttachPatternProjectResponse, error) {
	if err := validatePatternProjectMutation(req.GetProjectId(), req.GetExpectedLockVersion()); err != nil {
		return nil, err
	}
	if req.GetTechCardId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "tech_card_id is required")
	}
	project, err := s.repo.PatternProjects().AttachPatternProject(ctx, req.GetProjectId(), int(req.GetTechCardId()), req.GetExpectedLockVersion(), authsrv.GetAdminUsername(ctx))
	if err != nil {
		return nil, patternProjectError(err)
	}
	return &pb_admin.AttachPatternProjectResponse{Project: patternProjectToPB(*project)}, nil
}

func (s *Server) DetachPatternProject(ctx context.Context, req *pb_admin.DetachPatternProjectRequest) (*pb_admin.DetachPatternProjectResponse, error) {
	if err := validatePatternProjectMutation(req.GetProjectId(), req.GetExpectedLockVersion()); err != nil {
		return nil, err
	}
	project, err := s.repo.PatternProjects().DetachPatternProject(ctx, req.GetProjectId(), req.GetExpectedLockVersion(), authsrv.GetAdminUsername(ctx))
	if err != nil {
		return nil, patternProjectError(err)
	}
	return &pb_admin.DetachPatternProjectResponse{Project: patternProjectToPB(*project)}, nil
}

func (s *Server) DeletePatternProject(ctx context.Context, req *pb_admin.DeletePatternProjectRequest) (*pb_admin.DeletePatternProjectResponse, error) {
	if err := validatePatternProjectMutation(req.GetId(), req.GetExpectedLockVersion()); err != nil {
		return nil, err
	}
	project, err := s.repo.PatternProjects().DeletePatternProject(ctx, req.GetId(), req.GetExpectedLockVersion(), authsrv.GetAdminUsername(ctx))
	if err != nil {
		return nil, patternProjectError(err)
	}
	return &pb_admin.DeletePatternProjectResponse{LockVersion: project.LockVersion}, nil
}
