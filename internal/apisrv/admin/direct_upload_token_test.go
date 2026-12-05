package admin

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/stretchr/testify/require"
)

func duSigner(t *testing.T, now time.Time) *directUploadSigner {
	t.Helper()
	s, err := newDirectUploadSigner("test-pepper")
	require.NoError(t, err)
	s.now = func() time.Time { return now }
	return s
}

func duClaims() directUploadClaims {
	return directUploadClaims{
		Kind: "library", Key: "probe/t/k/files-library/2026/december/a.pdf",
		Team: 2, User: "max", UserID: 11, Size: 1000, ContentType: "application/pdf",
	}
}

func TestDirectUploadTokenRoundTrip(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	s := duSigner(t, t0)
	tok, err := s.sign(duClaims())
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(tok, "."))

	got, err := s.verify(tok)
	require.NoError(t, err)
	want := duClaims()
	want.Exp = t0.Add(directUploadCompleteTTL).Unix()
	require.Equal(t, want, got)
}

func TestDirectUploadTokenTamper(t *testing.T) {
	s := duSigner(t, time.Now())
	tok, err := s.sign(duClaims())
	require.NoError(t, err)
	payload, sig, _ := strings.Cut(tok, ".")

	// A payload rewritten to another key (or a bigger declared size) keeps the old signature: refused.
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	require.NoError(t, err)
	var c directUploadClaims
	require.NoError(t, json.Unmarshal(raw, &c))
	c.Key = "probe/t/other/files-library/2026/december/b.pdf"
	c.Size = 1 << 40
	forged, err := json.Marshal(c)
	require.NoError(t, err)
	_, err = s.verify(base64.RawURLEncoding.EncodeToString(forged) + "." + sig)
	require.ErrorIs(t, err, errUploadTokenInvalid)

	// One flipped signature byte.
	b, err := base64.RawURLEncoding.DecodeString(sig)
	require.NoError(t, err)
	b[0] ^= 1
	_, err = s.verify(payload + "." + base64.RawURLEncoding.EncodeToString(b))
	require.ErrorIs(t, err, errUploadTokenInvalid)

	for _, bad := range []string{"", ".", payload, payload + ".", "." + sig, payload + "." + sig + ".x", "!!!." + sig} {
		_, err := s.verify(bad)
		require.ErrorIs(t, err, errUploadTokenInvalid, "%q", bad)
	}

	// Signed with the raw pepper instead of the derived key (another pepper-signed thing): refused.
	m := hmac.New(sha256.New, []byte("test-pepper"))
	m.Write([]byte(payload))
	_, err = s.verify(payload + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil)))
	require.ErrorIs(t, err, errUploadTokenInvalid)

	// Another installation's pepper.
	other, err := newDirectUploadSigner("other-pepper")
	require.NoError(t, err)
	_, err = other.verify(tok)
	require.ErrorIs(t, err, errUploadTokenInvalid)
}

func TestDirectUploadTokenExpiry(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	s := duSigner(t, t0)
	tok, err := s.sign(duClaims())
	require.NoError(t, err)

	s.now = func() time.Time { return t0.Add(directUploadCompleteTTL - time.Second) }
	_, err = s.verify(tok)
	require.NoError(t, err)

	s.now = func() time.Time { return t0.Add(directUploadCompleteTTL) }
	_, err = s.verify(tok)
	require.ErrorIs(t, err, errUploadTokenExpired)
}

func TestDirectUploadTokenEmptyPepper(t *testing.T) {
	_, err := newDirectUploadSigner("  ")
	require.Error(t, err)
}

func TestDirectUploadTokenBindCaller(t *testing.T) {
	caller := func(team int64, user string, userID int64) context.Context {
		ctx := tenant.With(context.Background(), tenant.Team{ID: team})
		ctx = authsrv.PutWorkspace(ctx, authsrv.Workspace{UserID: userID})
		return authsrv.PutAdminUsername(ctx, user)
	}
	c := duClaims()

	require.NoError(t, c.bindCaller(caller(2, "max", 11), "library"))
	require.ErrorIs(t, c.bindCaller(caller(2, "max", 11), "content"), errUploadTokenKind)
	require.ErrorIs(t, c.bindCaller(caller(3, "max", 11), "library"), errUploadTokenCaller) // wrong team
	require.ErrorIs(t, c.bindCaller(caller(2, "eve", 11), "library"), errUploadTokenCaller) // wrong user
	require.ErrorIs(t, c.bindCaller(caller(2, "max", 12), "library"), errUploadTokenCaller) // same name, another platform user
	require.ErrorIs(t, c.bindCaller(context.Background(), "library"), errUploadTokenCaller) // no caller at all
}
