package auth

import (
	"context"
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/platformauth"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// With teams enabled, these refusals must all happen before a directory or DB lookup.
func TestExchangeOperatorEntryInput(t *testing.T) {
	s := newEdgeServer(t, nil)
	t.Cleanup(s.StopRateLimiter)
	s.SetPlatform(&platformstore.Store{}, platformstore.Config{BaseDomain: "beta.lekalo.studio", TokenPepper: jwtSecret})
	code, _, err := platformauth.NewOperatorCode()
	if err != nil {
		t.Fatal(err)
	}
	plain, _, err := platformauth.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	team := metadata.Pairs("x-team", "grbpwr")
	for _, tc := range []struct {
		name           string
		md             metadata.MD
		code, verifier string
	}{
		{"missing X-Team", nil, code, hsVerifier},
		{"ambiguous X-Team", metadata.Pairs("x-team", "grbpwr", "x-team", "other"), code, hsVerifier},
		{"short X-Team", metadata.Pairs("x-team", "ab"), code, hsVerifier},
		{"double hyphen X-Team", metadata.Pairs("x-team", "bad--team"), code, hsVerifier},
		{"malformed X-Team", metadata.Pairs("x-team", "bad/team"), code, hsVerifier},
		{"ordinary code", team, plain, hsVerifier},
		{"empty code", team, "", hsVerifier},
		{"missing verifier", team, code, ""},
		{"malformed verifier", team, code, hsVerifier + "!"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := metadata.NewIncomingContext(context.Background(), tc.md)
			res, err := s.ExchangeOperatorEntry(ctx, &auth.ExchangeOperatorEntryRequest{Code: tc.code, Verifier: tc.verifier})
			if res != nil || status.Code(err) != codes.InvalidArgument || status.Convert(err).Message() != "invalid or expired code" {
				t.Fatalf("got response %t, error %v", res != nil, err)
			}
		})
	}
}
