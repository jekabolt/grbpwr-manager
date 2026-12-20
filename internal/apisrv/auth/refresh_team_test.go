package auth

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// D1 F: the refresh reads the team the request names the way every team call does, the Host
// included: a team address with no X-Team still names its team (so a token of another team is
// refused there), and a disagreement or an unknown address is refused outright.
func TestRefreshRequestedTeam(t *testing.T) {
	s := &Server{edge: newEdge()}
	at := func(host, xteam string) context.Context {
		md := metadata.New(map[string]string{":authority": host})
		if xteam != "" {
			md.Set("x-team", xteam)
		}
		return metadata.NewIncomingContext(context.Background(), md)
	}
	for _, c := range []struct {
		host, xteam string
		want        int64
		code        codes.Code
	}{
		{"acme.lekalo.studio", "", edgeAcme.ID, codes.OK},
		{"api.lekalo.studio", "acme", edgeAcme.ID, codes.OK},
		{"api.lekalo.studio", "", 0, codes.OK},
		{"acme.lekalo.studio", "other", 0, codes.Unauthenticated},
		{"nope.lekalo.studio", "", 0, codes.Unauthenticated},
	} {
		got, err := s.requestedTeamID(at(c.host, c.xteam))
		if status.Code(err) != c.code || got != c.want {
			t.Errorf("%s / %q: got %d %v, want %d %v", c.host, c.xteam, got, status.Code(err), c.want, c.code)
		}
	}
}
