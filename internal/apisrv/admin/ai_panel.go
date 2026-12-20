package admin

import (
	"context"
	"net/http"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/aiprov/keyring"
	"github.com/jekabolt/grbpwr-manager/internal/aiprov/probe"
	"github.com/jekabolt/grbpwr-manager/internal/aiprov/registry"
	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// aiPanel is this package's only way to the AI panel's store functions and to the provider
// registry, the key ring, the key probe and the cost worker: the installation's provider keys
// (write, clear, seal, their state), switches, routes, defaults, fault badges, spend, the registry's
// reload and breakers. Every method takes the chain's proof (authsrv.ProviderAdmin) and refuses a
// zero one with console_only before anything is asked, so a panel method that rbac files under a
// team section by mistake still opens nothing to a team. ai_panel_test.go pins it: every method of
// aiPanel, exported or not, takes the proof and checks it first; outside this file nothing in the
// package holds or calls the registry or the ring, nor calls the store's AI().
//
// The designer tools' key reads are not in this package at all: app.go builds their clients with
// the registry's KeyFunc / OpenRouterImagesKeyFunc and hands this package only the clients.
type aiPanel struct {
	ai func() dependency.AI
	w  AIProvidersWiring
}

// AIProvidersWiring is what the AI providers panel needs from app.go.
type AIProvidersWiring struct {
	// Registry is the live configuration (app.go a.aireg): key sources, breakers, Reload after a write.
	Registry *registry.Registry
	// KeyRing seals a key before it is stored; a disabled ring (no AI_KEYS_MASTER_KEY) refuses to store.
	KeyRing *keyring.Ring
	// ProbeClient is the http.Client a key probe uses; nil = the probe package's default (8 s).
	ProbeClient *http.Client
	// Reconcile runs one provider's cost fetch after an accepted admin-key save. Nil = no worker;
	// existing Server tests and deliberately-disabled deployments keep doing nothing.
	Reconcile func(ctx context.Context, provider string)
}

// SetAIProviders wires the AI providers panel. A Server without it refuses the panel's RPCs with
// FailedPrecondition rather than panicking on a nil registry.
func (s *Server) SetAIProviders(w AIProvidersWiring) { s.aiWired = w }

func (s *Server) aiPanel() aiPanel { return aiPanel{ai: s.repo.AI, w: s.aiWired} }

// Wired refuses when the registry is not wired on this server.
func (p aiPanel) Wired(_ context.Context, op authsrv.ProviderAdmin) error {
	if err := op.Check(); err != nil {
		return err
	}
	if p.w.Registry == nil {
		return status.Error(codes.FailedPrecondition, "the AI provider registry is not wired on this server")
	}
	return nil
}

// ProvidersAt is the registry's provider states with the config version they were rendered from.
func (p aiPanel) ProvidersAt(_ context.Context, op authsrv.ProviderAdmin) ([]registry.ProviderState, uint64, error) {
	if err := op.Check(); err != nil {
		return nil, 0, err
	}
	states, version := p.w.Registry.ProvidersAt()
	return states, version, nil
}

// Reload makes this instance's registry read the configuration again.
func (p aiPanel) Reload(ctx context.Context, op authsrv.ProviderAdmin) error {
	if err := op.Check(); err != nil {
		return err
	}
	return p.w.Registry.Reload(ctx)
}

// ResetBreakers closes one provider's breakers: a key saved is a new chance.
func (p aiPanel) ResetBreakers(_ context.Context, op authsrv.ProviderAdmin, provider string) error {
	if err := op.Check(); err != nil {
		return err
	}
	p.w.Registry.ResetBreakers(provider)
	return nil
}

// MasterKeyPresent says whether keys can be sealed here (AI_KEYS_MASTER_KEY set).
func (p aiPanel) MasterKeyPresent(_ context.Context, op authsrv.ProviderAdmin) (bool, error) {
	if err := op.Check(); err != nil {
		return false, err
	}
	return p.w.KeyRing.Enabled(), nil
}

// SealKey seals a key for the store (keyring.SealProviderKey: the boot import's own path).
func (p aiPanel) SealKey(_ context.Context, op authsrv.ProviderAdmin, provider string, kind entity.AIKeyKind,
	value string) ([]byte, string, error) {
	if err := op.Check(); err != nil {
		return nil, "", err
	}
	return p.w.KeyRing.SealProviderKey(provider, string(kind), value)
}

// Probe checks a just-saved key against the provider's free endpoint.
func (p aiPanel) Probe(ctx context.Context, op authsrv.ProviderAdmin, provider string, kind entity.AIKeyKind,
	value string) (probe.Result, error) {
	if err := op.Check(); err != nil {
		return probe.Result{}, err
	}
	return probe.Probe(ctx, provider, kind, value, p.w.ProbeClient), nil
}

// StartReconcile starts one provider's cost fetch after an accepted admin-key save, detached from the
// RPC (which may end the moment it starts) under a worker-sized deadline; no worker = nothing.
func (p aiPanel) StartReconcile(ctx context.Context, op authsrv.ProviderAdmin, provider string) error {
	if err := op.Check(); err != nil {
		return err
	}
	reconcile := p.w.Reconcile
	if reconcile == nil {
		return nil
	}
	go func() {
		runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		reconcile(runCtx, provider)
	}()
	return nil
}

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
