package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/stretchr/testify/require"
)

// TestLibraryFileByObjectKey is what the direct-upload completion leans on to stay idempotent: the
// object key finds its row (whoever looks), a key with no row is sql.ErrNoRows, and a second row
// for one key is a unique violation the handler can recognise.
func TestLibraryFileByObjectKey(t *testing.T) {
	filesGuard(t)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	s, err := NewForTest(ctx, *testCfg)
	require.NoError(t, err)

	key := fmt.Sprintf("probe/files-library/2026/december/direct-%d.pdf", time.Now().UnixNano())
	insert := &entity.LibraryFileInsert{
		ObjectKey: key, FileName: "direct.pdf", ContentType: "application/pdf",
		SizeBytes: 13, Sha256: "abc", UploadedBy: "test-direct",
	}
	id, err := s.Files().AddFile(superCtx(ctx), insert, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = testDB.Exec(`DELETE FROM library_file WHERE id = ?`, id) })

	got, err := s.Files().GetFileIdByObjectKey(ctx, key)
	require.NoError(t, err)
	require.Equal(t, id, got)

	// No visibility predicate: another member's ctx still finds the row (the key is the secret).
	got, err = s.Files().GetFileIdByObjectKey(viewerCtx(ctx, "someone-else"), key)
	require.NoError(t, err)
	require.Equal(t, id, got)

	_, err = s.Files().GetFileIdByObjectKey(ctx, key+"-missing")
	require.True(t, errors.Is(err, sql.ErrNoRows), "want sql.ErrNoRows, got %v", err)

	_, err = s.Files().AddFile(superCtx(ctx), insert, nil, nil)
	require.Error(t, err)
	require.True(t, s.IsErrUniqueViolation(err), "a second row for one object key must be a unique violation, got %v", err)
}
