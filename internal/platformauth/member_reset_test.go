package platformauth

import (
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/stretchr/testify/require"
)

func TestUnitResetReturn(t *testing.T) {
	for slug, want := range map[string]string{
		"acme":         "&team=acme",
		"grbpwr":       "&team=grbpwr", // team #1: reserved for sign-up, a real team here
		"":             "",
		"Acme":         "",
		"a":            "",
		"acme&x=1":     "",
		"acme#token=x": "",
		"admin":        "",
		"ac--me":       "",
	} {
		require.Equal(t, want, ResetReturn(slug), "%q", slug)
	}
}

func TestUnitResetLetterLink(t *testing.T) {
	cfg := platformstore.Config{BaseDomain: "beta.lekalo.studio.", TokenPepper: strings.Repeat("p", 32)}
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)

	tok, l, err := ResetLetter(cfg, "carl@x.io", "acme", "Acme & Co", now)(7, nil)
	require.NoError(t, err)
	require.Regexp(t, `^https://beta\.lekalo\.studio/reset#token=[A-Za-z0-9_-]+&team=acme$`, l.Link)
	require.Equal(t, PurposeReset, tok.Purpose)
	require.Zero(t, tok.TeamID, "the token carries no team")
	require.Equal(t, now.Add(ResetTTL), tok.ExpiresAt)
	require.NotEmpty(t, l.Code)
	require.Equal(t, "reset", l.Template)
	require.Equal(t, "Acme & Co", l.TeamName, "the letter names the team that asked")

	_, l, err = ResetLetter(cfg, "carl@x.io", "", "", now)(7, nil)
	require.NoError(t, err)
	require.NotContains(t, l.Link, "team=")
	require.Empty(t, l.TeamName)
}
