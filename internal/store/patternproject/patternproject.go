// Package patternproject stores metadata for opaque Lekalo project ZIPs. Payload bytes stay in
// private object storage; this package only commits references and revision history.
package patternproject

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
)

type TxFunc func(ctx context.Context, f func(context.Context, dependency.Repository) error) error

type Store struct {
	storeutil.Base
	txFunc TxFunc
}

func New(base storeutil.Base, txFunc TxFunc) *Store {
	return &Store{Base: base, txFunc: txFunc}
}

const projectColumns = `id, title, tech_card_id, format, payload_object_key, payload_sha256,
	payload_size, current_revision, lock_version, created_by, created_at, updated_by, updated_at,
	deleted_by, deleted_at`

func projectByID(ctx context.Context, db dependency.DB, id string, liveOnly, forUpdate bool) (entity.PatternProject, error) {
	query := `SELECT ` + projectColumns + ` FROM pattern_project WHERE id = :id`
	if liveOnly {
		query += ` AND deleted_at IS NULL`
	}
	if forUpdate {
		query += ` FOR UPDATE`
	}
	return storeutil.QueryNamedOne[entity.PatternProject](ctx, db, query, map[string]any{"id": id})
}

func ensureTechCard(ctx context.Context, db dependency.DB, id int) error {
	if id <= 0 {
		return fmt.Errorf("%w: %d", entity.ErrPatternProjectTechCardNotFound, id)
	}
	var found int
	if err := db.QueryRowxContext(ctx, `SELECT id FROM tech_card WHERE id = ?`, id).Scan(&found); err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("%w: %d", entity.ErrPatternProjectTechCardNotFound, id)
		}
		return fmt.Errorf("check pattern project tech card %d: %w", id, err)
	}
	return nil
}

func (s *Store) ListPatternProjects(ctx context.Context, techCardID, limit, offset int) ([]entity.PatternProject, error) {
	params := map[string]any{"limit": limit, "offset": offset}
	query := `SELECT ` + projectColumns + ` FROM pattern_project WHERE deleted_at IS NULL`
	if techCardID > 0 {
		query += ` AND tech_card_id = :techCardID`
		params["techCardID"] = techCardID
	}
	query += ` ORDER BY updated_at DESC, id ASC LIMIT :limit OFFSET :offset`
	rows, err := storeutil.QueryListNamed[entity.PatternProject](ctx, s.DB, query, params)
	if err != nil {
		return nil, fmt.Errorf("list pattern projects: %w", err)
	}
	return rows, nil
}

func (s *Store) GetPatternProject(ctx context.Context, id string, revision uint32) (*entity.PatternProjectDocument, error) {
	project, err := projectByID(ctx, s.DB, id, true, false)
	if err != nil {
		return nil, err
	}
	if revision == 0 {
		revision = project.CurrentRevision
	}
	rev, err := storeutil.QueryNamedOne[entity.PatternProjectRevision](ctx, s.DB,
		`SELECT project_id, revision, payload_object_key, payload_sha256, payload_size, author, created_at
		   FROM pattern_project_revision WHERE project_id = :id AND revision = :revision`,
		map[string]any{"id": id, "revision": revision})
	if err != nil {
		return nil, err
	}
	return &entity.PatternProjectDocument{Project: project, Revision: rev}, nil
}

func (s *Store) SavePatternProject(ctx context.Context, save entity.PatternProjectSave, revisionLimit int) (*entity.PatternProject, []string, error) {
	if revisionLimit < 1 {
		revisionLimit = 1
	}
	var (
		project entity.PatternProject
		pruned  []string
	)
	err := s.txFunc(ctx, func(ctx context.Context, repo dependency.Repository) error {
		db := repo.DB()
		if save.ExpectedLockVersion == 0 {
			if save.TechCardID.Valid {
				if err := ensureTechCard(ctx, db, int(save.TechCardID.Int64)); err != nil {
					return err
				}
			}
			if err := storeutil.ExecNamed(ctx, db,
				`INSERT INTO pattern_project
					(id, title, tech_card_id, format, payload_object_key, payload_sha256, payload_size,
					 current_revision, lock_version, created_by, updated_by)
				 VALUES (:id, :title, :techCardID, :format, :objectKey, :sha256, :size, 1, 1, :actor, :actor)`,
				map[string]any{
					"id": save.ID, "title": save.Title, "techCardID": save.TechCardID,
					"format": save.Format, "objectKey": save.PayloadObjectKey,
					"sha256": save.PayloadSHA256, "size": save.PayloadSize, "actor": save.Actor,
				}); err != nil {
				return fmt.Errorf("insert pattern project: %w", err)
			}
			if err := insertRevision(ctx, db, save, 1); err != nil {
				return err
			}
		} else {
			live, err := projectByID(ctx, db, save.ID, true, true)
			if err != nil {
				return err
			}
			if live.LockVersion != save.ExpectedLockVersion {
				return &entity.PatternProjectConflictError{LiveVersion: live.LockVersion}
			}
			nextRevision := live.CurrentRevision + 1
			rows, err := storeutil.ExecNamedRows(ctx, db,
				`UPDATE pattern_project
				    SET title = :title, format = :format, payload_object_key = :objectKey,
				        payload_sha256 = :sha256, payload_size = :size,
				        current_revision = :revision, lock_version = lock_version + 1,
				        updated_by = :actor
				  WHERE id = :id AND deleted_at IS NULL AND lock_version = :expected`,
				map[string]any{
					"id": save.ID, "title": save.Title, "format": save.Format,
					"objectKey": save.PayloadObjectKey, "sha256": save.PayloadSHA256,
					"size": save.PayloadSize, "revision": nextRevision,
					"actor": save.Actor, "expected": save.ExpectedLockVersion,
				})
			if err != nil {
				return fmt.Errorf("update pattern project: %w", err)
			}
			if rows != 1 {
				return &entity.PatternProjectConflictError{LiveVersion: live.LockVersion}
			}
			if err := insertRevision(ctx, db, save, nextRevision); err != nil {
				return err
			}
			cutoff := int64(nextRevision) - int64(revisionLimit)
			if cutoff >= 1 {
				pruned, err = storeutil.QueryScalarListNamed[string](ctx, db,
					`SELECT payload_object_key FROM pattern_project_revision
					  WHERE project_id = :id AND revision <= :cutoff ORDER BY revision`,
					map[string]any{"id": save.ID, "cutoff": cutoff})
				if err != nil {
					return fmt.Errorf("list pruned pattern project revisions: %w", err)
				}
				if err := storeutil.ExecNamed(ctx, db,
					`DELETE FROM pattern_project_revision WHERE project_id = :id AND revision <= :cutoff`,
					map[string]any{"id": save.ID, "cutoff": cutoff}); err != nil {
					return fmt.Errorf("prune pattern project revisions: %w", err)
				}
			}
		}

		var err error
		project, err = projectByID(ctx, db, save.ID, true, false)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return &project, pruned, nil
}

func insertRevision(ctx context.Context, db dependency.DB, save entity.PatternProjectSave, revision uint32) error {
	if err := storeutil.ExecNamed(ctx, db,
		`INSERT INTO pattern_project_revision
			(project_id, revision, payload_object_key, payload_sha256, payload_size, author)
		 VALUES (:id, :revision, :objectKey, :sha256, :size, :actor)`,
		map[string]any{
			"id": save.ID, "revision": revision, "objectKey": save.PayloadObjectKey,
			"sha256": save.PayloadSHA256, "size": save.PayloadSize, "actor": save.Actor,
		}); err != nil {
		return fmt.Errorf("insert pattern project revision %d: %w", revision, err)
	}
	return nil
}

func (s *Store) ListPatternProjectRevisions(ctx context.Context, id string) ([]entity.PatternProjectRevision, error) {
	if _, err := projectByID(ctx, s.DB, id, true, false); err != nil {
		return nil, err
	}
	rows, err := storeutil.QueryListNamed[entity.PatternProjectRevision](ctx, s.DB,
		`SELECT project_id, revision, payload_object_key, payload_sha256, payload_size, author, created_at
		   FROM pattern_project_revision WHERE project_id = :id ORDER BY revision DESC`,
		map[string]any{"id": id})
	if err != nil {
		return nil, fmt.Errorf("list pattern project revisions: %w", err)
	}
	return rows, nil
}

func (s *Store) AttachPatternProject(ctx context.Context, id string, techCardID int, expectedLockVersion uint64, actor string) (*entity.PatternProject, error) {
	return s.setTechCard(ctx, id, sql.NullInt64{Int64: int64(techCardID), Valid: true}, expectedLockVersion, actor)
}

func (s *Store) DetachPatternProject(ctx context.Context, id string, expectedLockVersion uint64, actor string) (*entity.PatternProject, error) {
	return s.setTechCard(ctx, id, sql.NullInt64{}, expectedLockVersion, actor)
}

func (s *Store) setTechCard(ctx context.Context, id string, techCardID sql.NullInt64, expectedLockVersion uint64, actor string) (*entity.PatternProject, error) {
	var project entity.PatternProject
	err := s.txFunc(ctx, func(ctx context.Context, repo dependency.Repository) error {
		db := repo.DB()
		live, err := projectByID(ctx, db, id, true, true)
		if err != nil {
			return err
		}
		if live.LockVersion != expectedLockVersion {
			return &entity.PatternProjectConflictError{LiveVersion: live.LockVersion}
		}
		if techCardID.Valid {
			if err := ensureTechCard(ctx, db, int(techCardID.Int64)); err != nil {
				return err
			}
		}
		if err := storeutil.ExecNamed(ctx, db,
			`UPDATE pattern_project SET tech_card_id = :techCardID,
			        lock_version = lock_version + 1, updated_by = :actor
			  WHERE id = :id AND deleted_at IS NULL AND lock_version = :expected`,
			map[string]any{
				"id": id, "techCardID": techCardID, "actor": actor, "expected": expectedLockVersion,
			}); err != nil {
			return fmt.Errorf("attach pattern project: %w", err)
		}
		project, err = projectByID(ctx, db, id, true, false)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &project, nil
}

func (s *Store) DeletePatternProject(ctx context.Context, id string, expectedLockVersion uint64, actor string) (*entity.PatternProject, error) {
	var project entity.PatternProject
	err := s.txFunc(ctx, func(ctx context.Context, repo dependency.Repository) error {
		db := repo.DB()
		live, err := projectByID(ctx, db, id, true, true)
		if err != nil {
			return err
		}
		if live.LockVersion != expectedLockVersion {
			return &entity.PatternProjectConflictError{LiveVersion: live.LockVersion}
		}
		if err := storeutil.ExecNamed(ctx, db,
			`UPDATE pattern_project SET deleted_by = :actor, deleted_at = CURRENT_TIMESTAMP(6),
			        lock_version = lock_version + 1, updated_by = :actor
			  WHERE id = :id AND deleted_at IS NULL AND lock_version = :expected`,
			map[string]any{"id": id, "actor": actor, "expected": expectedLockVersion}); err != nil {
			return fmt.Errorf("delete pattern project: %w", err)
		}
		project, err = projectByID(ctx, db, id, false, false)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &project, nil
}
