package auth

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ProviderAdmin is the proof that the caller may manage the installation's AI providers: their
// keys, switches, routes, defaults and spend (the admin AI panel). The panel's functions take it as
// an argument, so a call without it does not compile, and a zero value is refused: a mistake in the
// rbac table (a new panel method filed under a team section) cannot open the installation's keys to
// a team, because no team chain makes one.
//
// Only this package makes a non-zero value, and only in two places, after every check of its
// chain (provider_admin_test.go pins them):
//   - consoleAdminChain: teams mode on, an operator signed in to the console;
//   - adminChain with teams mode off: the installation's super (one store, no teams, no console).
//
// The designer tools' own key reads (voice, translate, enhance-text, suggestions) do not go
// through it: they ask the provider registry, which reads the store directly.
type ProviderAdmin struct {
	handle string
}

// Handle is the username the panel's writes record.
func (p ProviderAdmin) Handle() string { return p.handle }

// Check is the refusal every panel function starts with: a zero proof answers console_only.
func (p ProviderAdmin) Check() error {
	if p.handle == "" {
		return status.Error(codes.PermissionDenied, msgConsoleOnly)
	}
	return nil
}

type providerAdminKey struct{}

// withProviderAdmin is the one constructor; see ProviderAdmin for its two callers.
func withProviderAdmin(ctx context.Context, handle string) context.Context {
	if handle == "" {
		return ctx
	}
	return context.WithValue(ctx, providerAdminKey{}, ProviderAdmin{handle: handle})
}

// ProviderAdminFrom is the proof the chain put on ctx; none answers console_only.
func ProviderAdminFrom(ctx context.Context) (ProviderAdmin, error) {
	p, _ := ctx.Value(providerAdminKey{}).(ProviderAdmin)
	return p, p.Check()
}

// WithProviderAdminForTest is the proof for another package's tests. It panics outside a test
// binary, so a production path cannot mint one through it.
func WithProviderAdminForTest(ctx context.Context, handle string) context.Context {
	if !testing.Testing() {
		panic("auth: WithProviderAdminForTest outside a test")
	}
	return withProviderAdmin(ctx, handle)
}
