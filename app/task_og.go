package app

import (
	"context"
	"database/sql"
	"errors"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

// taskPreviewLookup resolves a task link preview: the team by its slug (a retired slug in its
// redirect window too), then the task by ticker or record id in that team's database. A team that
// is not live (pending, deleted, …) answers like a missing task.
func (a *App) taskPreviewLookup(ctx context.Context, slug, ref string) (entity.TaskPreview, bool, error) {
	if a.workerTeams == nil {
		return entity.TaskPreview{}, false, nil
	}
	team, err := a.workerTeams.BySlug(ctx, slug)
	if errors.Is(err, tenant.ErrNotFound) {
		return entity.TaskPreview{}, false, nil
	}
	if err != nil {
		return entity.TaskPreview{}, false, err
	}
	if team.Status != tenant.StatusActive && team.Status != tenant.StatusSuspended {
		return entity.TaskPreview{}, false, nil
	}
	p, err := a.db.Tasks().GetTaskPreview(tenant.With(ctx, team), ref)
	if errors.Is(err, sql.ErrNoRows) {
		return entity.TaskPreview{}, false, nil
	}
	if err != nil {
		return entity.TaskPreview{}, false, err
	}
	return p, true, nil
}
