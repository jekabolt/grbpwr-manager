package admin

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"testing"
	"time"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/dependency/mocks"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const patternProjectTestID = "AAAAAAAAAAAAAAAAAAAAAAAAAA"

type patternProjectObjectsFake struct {
	uploadKey string
	removed   []string
}

func (f *patternProjectObjectsFake) UploadPatternProjectObject(context.Context, string, []byte) (string, error) {
	return f.uploadKey, nil
}

func (f *patternProjectObjectsFake) GetPatternProjectObject(context.Context, string) ([]byte, error) {
	return nil, nil
}

func (f *patternProjectObjectsFake) RemovePatternProjectObjects(_ context.Context, keys ...string) error {
	f.removed = append(f.removed, keys...)
	return nil
}

func patternProjectSHA(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func patternProjectServiceRig(t *testing.T, objects *patternProjectObjectsFake) (*Server, *mocks.MockPatternProjects) {
	t.Helper()
	projects := mocks.NewMockPatternProjects(t)
	repo := mocks.NewMockRepository(t)
	repo.EXPECT().PatternProjects().Return(projects).Maybe()
	return &Server{
		repo:                        repo,
		patternProjectObjects:       objects,
		patternProjectRevisionLimit: 2,
	}, projects
}

func TestSavePatternProjectCASConflictNamesLiveVersion(t *testing.T) {
	objects := &patternProjectObjectsFake{uploadKey: "pattern-projects/test/new.zip"}
	server, projects := patternProjectServiceRig(t, objects)
	payload := []byte("opaque zip")
	projects.EXPECT().SavePatternProject(mock.Anything, mock.AnythingOfType("entity.PatternProjectSave"), 2).
		Return(nil, nil, &entity.PatternProjectConflictError{LiveVersion: 7})

	_, err := server.SavePatternProject(context.Background(), &pb_admin.SavePatternProjectRequest{
		ProjectId: patternProjectTestID, Title: "Shirt", Format: entity.PatternProjectFormatLekaloShirtV1,
		Payload: payload, PayloadSha256: patternProjectSHA(payload), ExpectedLockVersion: 3,
	})

	require.Equal(t, codes.Aborted, status.Code(err))
	require.Contains(t, err.Error(), "live lock_version is 7")
	require.Equal(t, []string{objects.uploadKey}, objects.removed, "failed CAS must remove the unreferenced upload")
}

func TestSavePatternProjectRejectsOversizePayload(t *testing.T) {
	objects := &patternProjectObjectsFake{uploadKey: "unused"}
	server, _ := patternProjectServiceRig(t, objects)
	payload := make([]byte, entity.PatternProjectMaxPayloadBytes+1)

	_, err := server.SavePatternProject(context.Background(), &pb_admin.SavePatternProjectRequest{
		Title: "Shirt", Format: entity.PatternProjectFormatLekaloShirtV1,
		Payload: payload, PayloadSha256: patternProjectSHA(payload),
	})

	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.Empty(t, objects.removed)
}

func TestSavePatternProjectChecksClaimedSHA(t *testing.T) {
	objects := &patternProjectObjectsFake{uploadKey: "unused"}
	server, _ := patternProjectServiceRig(t, objects)
	payload := []byte("opaque zip")

	_, err := server.SavePatternProject(context.Background(), &pb_admin.SavePatternProjectRequest{
		Title: "Shirt", Format: entity.PatternProjectFormatLekaloShirtV1,
		Payload: payload, PayloadSha256: patternProjectSHA([]byte("different")),
	})

	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Contains(t, err.Error(), "does not match")
	require.Empty(t, objects.removed)
}

func TestPatternProjectAttachDetachUseCAS(t *testing.T) {
	server, projects := patternProjectServiceRig(t, &patternProjectObjectsFake{})
	now := time.Now().UTC()
	projects.EXPECT().AttachPatternProject(mock.Anything, patternProjectTestID, 42, uint64(4), mock.Anything).
		Return(&entity.PatternProject{
			ID: patternProjectTestID, Title: "Shirt", TechCardID: sql.NullInt64{Int64: 42, Valid: true},
			LockVersion: 5, CreatedAt: now, UpdatedAt: now,
		}, nil)
	projects.EXPECT().DetachPatternProject(mock.Anything, patternProjectTestID, uint64(5), mock.Anything).
		Return(&entity.PatternProject{
			ID: patternProjectTestID, Title: "Shirt", LockVersion: 6, CreatedAt: now, UpdatedAt: now,
		}, nil)

	attached, err := server.AttachPatternProject(context.Background(), &pb_admin.AttachPatternProjectRequest{
		ProjectId: patternProjectTestID, TechCardId: 42, ExpectedLockVersion: 4,
	})
	require.NoError(t, err)
	require.Equal(t, int32(42), attached.GetProject().GetTechCardId())
	require.Equal(t, uint64(5), attached.GetProject().GetLockVersion())

	detached, err := server.DetachPatternProject(context.Background(), &pb_admin.DetachPatternProjectRequest{
		ProjectId: patternProjectTestID, ExpectedLockVersion: 5,
	})
	require.NoError(t, err)
	require.Zero(t, detached.GetProject().GetTechCardId())
	require.Equal(t, uint64(6), detached.GetProject().GetLockVersion())
}

func TestSavePatternProjectPassesRevisionLimitAndRemovesPrunedObjects(t *testing.T) {
	objects := &patternProjectObjectsFake{uploadKey: "pattern-projects/test/current.zip"}
	server, projects := patternProjectServiceRig(t, objects)
	payload := []byte("opaque zip")
	now := time.Now().UTC()
	projects.EXPECT().SavePatternProject(mock.Anything, mock.AnythingOfType("entity.PatternProjectSave"), 2).
		RunAndReturn(func(_ context.Context, save entity.PatternProjectSave, limit int) (*entity.PatternProject, []string, error) {
			require.Equal(t, 2, limit)
			require.Equal(t, objects.uploadKey, save.PayloadObjectKey)
			require.Equal(t, patternProjectSHA(payload), save.PayloadSHA256)
			return &entity.PatternProject{
				ID: patternProjectTestID, Title: save.Title, Format: save.Format,
				CurrentRevision: 3, LockVersion: 3, CreatedAt: now, UpdatedAt: now,
			}, []string{"pattern-projects/test/revision-1.zip"}, nil
		})

	response, err := server.SavePatternProject(context.Background(), &pb_admin.SavePatternProjectRequest{
		ProjectId: patternProjectTestID, Title: "Shirt", Format: entity.PatternProjectFormatLekaloShirtV1,
		Payload: payload, PayloadSha256: patternProjectSHA(payload), ExpectedLockVersion: 2,
	})

	require.NoError(t, err)
	require.Equal(t, uint32(3), response.GetProject().GetCurrentRevision())
	require.Equal(t, []string{"pattern-projects/test/revision-1.zip"}, objects.removed)
}

func TestPatternProjectCreationReceipt(t *testing.T) {
	objects := &patternProjectObjectsFake{uploadKey: "pattern-projects/test/creation.zip"}
	server, projects := patternProjectServiceRig(t, objects)
	payload := []byte("first project")
	req := &pb_admin.SavePatternProjectRequest{Title: "Shirt", Format: entity.PatternProjectFormatLekaloShirtV1, Payload: payload, PayloadSha256: patternProjectSHA(payload)}
	for _, id := range []string{"bad", "AAAAAAAAAAAAAAAAAAAAAAAAA1", "AAAAAAAAAAAAAAAAAAAAAAAAA/"} {
		req.CreationId = id
		_, err := server.SavePatternProject(context.Background(), req)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	}
	req.CreationId = patternProjectTestID
	req.ProjectId = patternProjectTestID
	req.ExpectedLockVersion = 1
	_, err := server.SavePatternProject(context.Background(), req)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	req.ProjectId = ""
	_, err = server.SavePatternProject(context.Background(), req)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	req.ExpectedLockVersion = 0
	for _, key := range []string{patternProjectTestID, ""} {
		req.CreationId = key
		projects.EXPECT().SavePatternProject(mock.Anything, mock.AnythingOfType("entity.PatternProjectSave"), 2).
			RunAndReturn(func(_ context.Context, save entity.PatternProjectSave, limit int) (*entity.PatternProject, []string, error) {
				require.Zero(t, save.ExpectedLockVersion)
				require.True(t, validPatternProjectID(save.ID))
				if key != "" {
					require.Equal(t, key, save.ID)
				}
				return &entity.PatternProject{ID: save.ID, Title: save.Title, Format: save.Format, CurrentRevision: 1, LockVersion: 1}, nil, nil
			}).Once()
		resp, err := server.SavePatternProject(context.Background(), req)
		require.NoError(t, err)
		if key != "" {
			require.Equal(t, key, resp.GetProject().GetId())
		}
	}
}

func TestPatternProjectReplayOnlyAcknowledgesTheOriginalCreation(t *testing.T) {
	payload := []byte("original")
	req := &pb_admin.SavePatternProjectRequest{Title: "Shirt", Format: entity.PatternProjectFormatLekaloShirtV1, Payload: payload, PayloadSha256: patternProjectSHA(payload), CreationId: patternProjectTestID}
	seed := entity.PatternProject{CreatedBy: "taylor", ID: patternProjectTestID, Title: req.Title, Format: req.Format, PayloadSHA256: req.PayloadSha256, PayloadSize: uint64(len(payload)), CurrentRevision: 1, LockVersion: 1, PayloadObjectKey: "kept.zip"}
	for _, variant := range []string{"same", "actor", "no actor", "lock", "revision", "bytes", "card", "title", "format", "size"} {
		t.Run(variant, func(t *testing.T) {
			objects := &patternProjectObjectsFake{uploadKey: "retry.zip"}
			server, projects := patternProjectServiceRig(t, objects)
			old := seed
			actor := "taylor"
			switch variant {
			case "actor":
				actor = "alex"
			case "no actor":
				actor = ""
				old.CreatedBy = ""
			case "format":
				old.Format = "other"
			case "size":
				old.PayloadSize++
			case "lock":
				old.LockVersion++
			case "revision":
				old.CurrentRevision++
			case "bytes":
				old.PayloadSHA256 = patternProjectSHA([]byte("modified"))
			case "card":
				old.TechCardID = sql.NullInt64{Int64: 9, Valid: true}
			case "title":
				old.Title = "Other"
			}
			dup := status.Error(codes.AlreadyExists, "duplicate")
			server.repo.(*mocks.MockRepository).EXPECT().IsErrUniqueViolation(dup).Return(true).Once()
			projects.EXPECT().SavePatternProject(mock.Anything, mock.Anything, 2).Return(nil, nil, dup).Once()
			projects.EXPECT().GetPatternProject(mock.Anything, patternProjectTestID, uint32(0)).Return(&entity.PatternProjectDocument{Project: old}, nil).Once()
			resp, err := server.SavePatternProject(authsrv.PutAdminUsername(context.Background(), actor), req)
			require.Equal(t, []string{"retry.zip"}, objects.removed)
			if variant == "same" {
				require.NoError(t, err)
				require.Equal(t, patternProjectTestID, resp.GetProject().GetId())
			} else {
				require.Equal(t, codes.Aborted, status.Code(err))
			}
		})
	}
}
