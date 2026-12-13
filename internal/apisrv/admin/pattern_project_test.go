package admin

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"testing"
	"time"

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
