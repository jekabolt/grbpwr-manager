// Package techcardfiles files a tech card's media and library files into the shared library tree
// (0492):
//
//	library / <collection> / <item> / dxf | moodboard | prototyping | fittings / <YYYY-MM-DD> | other
//
// The folders are ordinary library_folder rows marked with system_role (+ tech_card_id, fitting_id,
// system_key for the collection). The server finds its own folders by those marks, never by name, so
// a renamed card renames its item folder, a changed collection moves it, and a folder a person moved
// is not created twice. A name a person already uses among the siblings is never taken: the system
// folder becomes «name (2)».
//
// Manual moves are free. A row is filed only when it is out of every folder AND library_card_filed
// has no record of it; filing records it, so a row a person moved anywhere — even back out of every
// folder — is never moved again. The same record makes a media shared by two cards land with
// whichever card files it first.
//
// Pattern versions (tech_card_size_pattern + history) get one library_file mirror row per object key,
// sharing the pattern's object (source='tech_card_pattern'). library_pattern_mirror remembers every
// key ever mirrored, so a mirror row a person deleted is never created again.
package techcardfiles

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
)

// TxFunc executes f within a transaction.
type TxFunc func(ctx context.Context, f func(context.Context, dependency.Repository) error) error

// Store implements dependency.TechCardFiles.
type Store struct {
	storeutil.Base
	txFunc TxFunc
}

// New creates the filing store.
func New(base storeutil.Base, txFunc TxFunc) *Store {
	return &Store{Base: base, txFunc: txFunc}
}

var _ dependency.TechCardFiles = (*Store)(nil)

// errDryRun rolls the dry run's transaction back after it has done every write a real run would.
var errDryRun = errors.New("techcardfiles: dry run")

// File files one tech card in its own transaction. Idempotent: a second call with nothing new
// changes nothing. A missing card and a backend-owned system card are no-ops.
func (s *Store) File(ctx context.Context, techCardID int) error {
	if techCardID <= 0 {
		return nil
	}
	return s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		_, err := fileCard(ctx, rep.DB(), techCardID)
		return err
	})
}

// FileRelated files every tech card ref points at, each in its own transaction; ids that point
// nowhere are skipped. One card failing does not stop the others; the errors are joined.
func (s *Store) FileRelated(ctx context.Context, ref entity.TechCardFilingRef) error {
	ids, err := relatedCardIDs(ctx, s.DB, ref)
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		if err := s.File(ctx, id); err != nil {
			errs = append(errs, fmt.Errorf("file tech card %d: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// relatedCardIDs resolves ref to tech card ids, ascending. Zero ids match nothing (ids start at 1).
func relatedCardIDs(ctx context.Context, db dependency.DB, ref entity.TechCardFilingRef) ([]int, error) {
	if ref == (entity.TechCardFilingRef{}) {
		return nil, nil
	}
	ids, err := storeutil.QueryScalarListNamed[int](ctx, db, `
		SELECT id FROM (
			SELECT tc.id FROM tech_card tc WHERE tc.id = :card
			UNION SELECT f.tech_card_id FROM fitting f WHERE f.id = :fitting AND f.tech_card_id IS NOT NULL
			UNION SELECT sm.tech_card_id FROM sample sm WHERE sm.id = :sample
			UNION SELECT dp.tech_card_id FROM design_picture dp WHERE dp.id = :picture
			UNION SELECT t.tech_card_id FROM task t WHERE t.id = :task AND t.tech_card_id IS NOT NULL
			UNION SELECT f.tech_card_id FROM task t JOIN fitting f ON f.id = t.fitting_id
				WHERE t.id = :task AND f.tech_card_id IS NOT NULL
			UNION SELECT sm.tech_card_id FROM task t JOIN sample sm ON sm.id = t.sample_id WHERE t.id = :task
		) related ORDER BY id`,
		map[string]any{
			"card": ref.TechCardId, "fitting": ref.FittingId, "sample": ref.SampleId,
			"picture": ref.DesignPictureId, "task": ref.TaskId,
		})
	if err != nil {
		return nil, fmt.Errorf("failed to resolve tech cards to file: %w", err)
	}
	return ids, nil
}

// FileAll files every ordinary tech card, in id order.
//
// A real run gives each card its own transaction: one card that fails is logged and skipped, the
// others still land, and the error at the end names how many failed (the next run repairs them).
// A dry run files every card inside ONE transaction and rolls it back, so its numbers are exactly
// what a real run would do and nothing is written.
func (s *Store) FileAll(ctx context.Context, dryRun bool) (entity.TechCardFilingReport, error) {
	ids, err := listCardIDs(ctx, s.DB)
	if err != nil {
		return entity.TechCardFilingReport{}, err
	}
	var results []cardResult
	if dryRun {
		err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
			results = results[:0]
			if err := releaseOrphanFolders(ctx, rep.DB()); err != nil {
				return err
			}
			for _, id := range ids {
				if err := ctx.Err(); err != nil {
					return err
				}
				r, err := fileCard(ctx, rep.DB(), id)
				if err != nil {
					return fmt.Errorf("file tech card %d: %w", id, err)
				}
				if r.ok {
					results = append(results, r)
				}
			}
			return errDryRun
		})
		if !errors.Is(err, errDryRun) {
			return entity.TechCardFilingReport{}, err
		}
		return buildReport(results, true), nil
	}

	if err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		return releaseOrphanFolders(ctx, rep.DB())
	}); err != nil {
		return entity.TechCardFilingReport{}, err
	}
	failed := 0
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return buildReport(results, false), err
		}
		var r cardResult
		err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
			var err error
			r, err = fileCard(ctx, rep.DB(), id)
			return err
		})
		if err != nil {
			failed++
			slog.Default().WarnContext(ctx, "can't file tech card into library",
				slog.Int("tech_card_id", id), slog.String("err", err.Error()))
			continue
		}
		if r.ok {
			results = append(results, r)
		}
	}
	report := buildReport(results, false)
	if failed > 0 {
		return report, fmt.Errorf("%d of %d tech cards were not filed", failed, len(ids))
	}
	return report, nil
}

// buildReport sums the per-card results into totals and one line per collection, by name.
func buildReport(results []cardResult, dryRun bool) entity.TechCardFilingReport {
	out := entity.TechCardFilingReport{DryRun: dryRun, Collections: []entity.TechCardFilingCollection{}}
	byName := map[string]*entity.TechCardFilingCollection{}
	for _, r := range results {
		out.Add(r.counts)
		line, ok := byName[r.collection]
		if !ok {
			line = &entity.TechCardFilingCollection{Collection: r.collection}
			byName[r.collection] = line
		}
		line.Add(r.counts)
	}
	for _, line := range byName {
		out.Collections = append(out.Collections, *line)
	}
	sort.Slice(out.Collections, func(i, j int) bool {
		return out.Collections[i].Collection < out.Collections[j].Collection
	})
	return out
}
