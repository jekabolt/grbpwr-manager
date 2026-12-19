package admin

import (
	"context"
	"time"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
)

// aiPanel is this package's only way to the AI panel's store functions: the installation's provider
// keys (write, clear, their state), switches, routes, defaults, fault badges and spend. Every method
// takes the chain's proof (authsrv.ProviderAdmin) and refuses a zero one with console_only before
// the store is asked anything, so a panel method that rbac files under a team section by mistake
// still opens nothing to a team. ai_panel_test.go pins both: the methods' shape and refusal, and
// that no other file of the package calls the store's AI().
//
// The designer tools' key reads are not here: they go through the provider registry.
type aiPanel struct {
	ai func() dependency.AI
}

func (s *Server) aiPanel() aiPanel { return aiPanel{ai: s.repo.AI} }

// ReadConfig is the panel's configuration rows, keys' state included.
func (p aiPanel) ReadConfig(ctx context.Context, op authsrv.ProviderAdmin) (*entity.AIConfig, error) {
	if err := op.Check(); err != nil {
		return nil, err
	}
	return p.ai().GetConfig(ctx)
}

// RecentFaults is the panel's provider badges.
func (p aiPanel) RecentFaults(ctx context.Context, op authsrv.ProviderAdmin, since time.Time) (map[string]string, error) {
	if err := op.Check(); err != nil {
		return nil, err
	}
	return p.ai().RecentFaults(ctx, since)
}

// SwitchProvider switches a provider on or off.
func (p aiPanel) SwitchProvider(ctx context.Context, op authsrv.ProviderAdmin, key string, patch entity.AIProviderPatch,
	expectedVersion uint64) error {
	if err := op.Check(); err != nil {
		return err
	}
	return p.ai().UpdateProvider(ctx, key, patch, expectedVersion, op.Handle())
}

// WriteKey stores a sealed key in a slot; nil enc clears it.
func (p aiPanel) WriteKey(ctx context.Context, op authsrv.ProviderAdmin, key string, kind entity.AIKeyKind, enc []byte,
	last4 string) error {
	if err := op.Check(); err != nil {
		return err
	}
	return p.ai().SetProviderKey(ctx, key, kind, enc, last4, op.Handle())
}

// SetDefaults sets the default chat and/or image provider.
func (p aiPanel) SetDefaults(ctx context.Context, op authsrv.ProviderAdmin, patch entity.AIDefaultsPatch,
	expectedVersion uint64) error {
	if err := op.Check(); err != nil {
		return err
	}
	return p.ai().SetDefaults(ctx, patch, expectedVersion, op.Handle())
}

// SetRoute replaces one purpose's route.
func (p aiPanel) SetRoute(ctx context.Context, op authsrv.ProviderAdmin, purpose string, candidates []entity.AIRouteCandidate,
	expectedVersion uint64) error {
	if err := op.Check(); err != nil {
		return err
	}
	return p.ai().SetRoute(ctx, purpose, candidates, expectedVersion, op.Handle())
}

// SpendReport is the spend over a period.
func (p aiPanel) SpendReport(ctx context.Context, op authsrv.ProviderAdmin, fromDay, toDay string) (*entity.AISpendReport, error) {
	if err := op.Check(); err != nil {
		return nil, err
	}
	return p.ai().SpendReport(ctx, fromDay, toDay)
}
