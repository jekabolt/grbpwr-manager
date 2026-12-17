package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/stretchr/testify/require"
)

// TestPatternProjectLifecycleAndRevisionRetention runs against the throwaway MySQL database owned
// by this package's TestMain. It pins CAS, immutable revision selection, retention, card attachment,
// detachment and soft deletion without involving object storage.
func TestPatternProjectLifecycleAndRevisionRetention(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	s, err := NewForTest(ctx, *testCfg)
	require.NoError(t, err)
	defer s.Close()
	projects := s.PatternProjects()
	cardID := seedSpineStyle(ctx, t, "PATTERN-PROJECT")
	const projectID = "AAAAAAAAAAAAAAAAAAAAAAAAAA"
	t.Cleanup(func() {
		_, _ = testDB.ExecContext(context.Background(), `DELETE FROM pattern_project WHERE id = ?`, projectID)
	})

	save := entity.PatternProjectSave{
		ID: projectID, Title: "Sample shirt", Format: entity.PatternProjectFormatLekaloShirtV1,
		PayloadObjectKey: "pattern-projects/test/revision-1.zip", PayloadSHA256: strings.Repeat("a", 64),
		PayloadSize: 484634, Actor: "anna",
	}
	created, pruned, err := projects.SavePatternProject(ctx, save, 2)
	require.NoError(t, err)
	require.Empty(t, pruned)
	require.Equal(t, uint64(1), created.LockVersion)
	require.Equal(t, uint32(1), created.CurrentRevision)

	listed, err := projects.ListPatternProjects(ctx, 0, 100, 0)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, projectID, listed[0].ID)

	save.Title = "Sample shirt v2"
	save.PayloadObjectKey = "pattern-projects/test/revision-2.zip"
	save.PayloadSize++
	save.ExpectedLockVersion = 1
	updated, pruned, err := projects.SavePatternProject(ctx, save, 2)
	require.NoError(t, err)
	require.Empty(t, pruned)
	require.Equal(t, uint64(2), updated.LockVersion)
	require.Equal(t, uint32(2), updated.CurrentRevision)

	stale := save
	stale.PayloadObjectKey = "pattern-projects/test/stale.zip"
	_, _, err = projects.SavePatternProject(ctx, stale, 2)
	require.ErrorIs(t, err, entity.ErrPatternProjectConflict)
	var conflict *entity.PatternProjectConflictError
	require.True(t, errors.As(err, &conflict))
	require.Equal(t, uint64(2), conflict.LiveVersion)

	save.PayloadObjectKey = "pattern-projects/test/revision-3.zip"
	save.PayloadSize++
	save.ExpectedLockVersion = 2
	updated, pruned, err = projects.SavePatternProject(ctx, save, 2)
	require.NoError(t, err)
	require.Equal(t, []string{"pattern-projects/test/revision-1.zip"}, pruned)
	require.Equal(t, uint64(3), updated.LockVersion)
	require.Equal(t, uint32(3), updated.CurrentRevision)

	revisions, err := projects.ListPatternProjectRevisions(ctx, projectID)
	require.NoError(t, err)
	require.Len(t, revisions, 2)
	require.Equal(t, []uint32{3, 2}, []uint32{revisions[0].Revision, revisions[1].Revision})
	_, err = projects.GetPatternProject(ctx, projectID, 1)
	require.ErrorIs(t, err, sql.ErrNoRows)
	revisionTwo, err := projects.GetPatternProject(ctx, projectID, 2)
	require.NoError(t, err)
	require.Equal(t, "pattern-projects/test/revision-2.zip", revisionTwo.Revision.PayloadObjectKey)
	latest, err := projects.GetPatternProject(ctx, projectID, 0)
	require.NoError(t, err)
	require.Equal(t, uint32(3), latest.Revision.Revision)

	attached, err := projects.AttachPatternProject(ctx, projectID, cardID, 3, "boris")
	require.NoError(t, err)
	require.True(t, attached.TechCardID.Valid)
	require.Equal(t, int64(cardID), attached.TechCardID.Int64)
	require.Equal(t, uint64(4), attached.LockVersion)
	byCard, err := projects.ListPatternProjects(ctx, cardID, 100, 0)
	require.NoError(t, err)
	require.Len(t, byCard, 1)

	detached, err := projects.DetachPatternProject(ctx, projectID, 4, "boris")
	require.NoError(t, err)
	require.False(t, detached.TechCardID.Valid)
	require.Equal(t, uint64(5), detached.LockVersion)

	deleted, err := projects.DeletePatternProject(ctx, projectID, 5, "boris")
	require.NoError(t, err)
	require.True(t, deleted.DeletedAt.Valid)
	require.Equal(t, uint64(6), deleted.LockVersion)
	listed, err = projects.ListPatternProjects(ctx, 0, 100, 0)
	require.NoError(t, err)
	require.Empty(t, listed)
	_, err = projects.GetPatternProject(ctx, projectID, 0)
	require.ErrorIs(t, err, sql.ErrNoRows)
}
