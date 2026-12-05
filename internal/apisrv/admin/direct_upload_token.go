package admin

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

// THE DIRECT-UPLOAD TOKEN. The presign call hands it out next to the presigned PUT; the complete
// call takes it back and learns from it — not from the client — which object it is completing, how
// many bytes were declared, and for whom. Format: base64url(payload) "." base64url(HMAC-SHA256).
//
// The key is not the pepper itself: it is HMAC(pepper, a label of this use), so a token of this
// file can never verify as any other pepper-signed thing (pattern links, file links, run packs) nor
// the other way round.

// directUploadCompleteTTL is how long a token accepts its completion. Longer than the PUT's own
// window (bucket.DirectUploadPutTTL): a 90 MB PUT that started at minute 14 still has to finish.
const directUploadCompleteTTL = time.Hour

const directUploadKeyLabel = "grbpwr direct-upload token v1"

var (
	errUploadTokenInvalid = errors.New("invalid upload token")
	errUploadTokenExpired = errors.New("upload token expired")
	errUploadTokenKind    = errors.New("upload token is for another kind of upload")
	errUploadTokenCaller  = errors.New("upload token belongs to another user or team")
)

// directUploadClaims is the signed payload. Short json names: the token rides in a JSON body and
// in logs of the client, nothing reads it but this file.
type directUploadClaims struct {
	Kind        string `json:"k"`
	Key         string `json:"o"`
	Team        int64  `json:"t"`
	User        string `json:"u"`
	UserID      int64  `json:"uid,omitempty"`
	Size        int64  `json:"s"`
	ContentType string `json:"ct"`
	ImportID    string `json:"i,omitempty"`
	Exp         int64  `json:"e"`
}

type directUploadSigner struct {
	key []byte
	now func() time.Time
}

func newDirectUploadSigner(pepper string) (*directUploadSigner, error) {
	if strings.TrimSpace(pepper) == "" {
		return nil, errors.New("direct upload: empty pepper")
	}
	m := hmac.New(sha256.New, []byte(pepper))
	m.Write([]byte(directUploadKeyLabel))
	return &directUploadSigner{key: m.Sum(nil), now: time.Now}, nil
}

func (s *directUploadSigner) mac(payload string) []byte {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte(payload))
	return m.Sum(nil)
}

// sign stamps the expiry (now + directUploadCompleteTTL) and returns the token.
func (s *directUploadSigner) sign(c directUploadClaims) (string, error) {
	c.Exp = s.now().Add(directUploadCompleteTTL).Unix()
	raw, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("encode upload token: %w", err)
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	return payload + "." + base64.RawURLEncoding.EncodeToString(s.mac(payload)), nil
}

// verify checks the signature in constant time, then the expiry. It says nothing about the caller:
// bindCaller does.
func (s *directUploadSigner) verify(token string) (directUploadClaims, error) {
	payload, sig, ok := strings.Cut(strings.TrimSpace(token), ".")
	if !ok || payload == "" || sig == "" {
		return directUploadClaims{}, errUploadTokenInvalid
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(got, s.mac(payload)) {
		return directUploadClaims{}, errUploadTokenInvalid
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return directUploadClaims{}, errUploadTokenInvalid
	}
	var c directUploadClaims
	if err := json.Unmarshal(raw, &c); err != nil || c.Key == "" || c.Kind == "" {
		return directUploadClaims{}, errUploadTokenInvalid
	}
	if s.now().Unix() >= c.Exp {
		return directUploadClaims{}, errUploadTokenExpired
	}
	return c, nil
}

// directUploadCaller is who a presign or a completion runs for: the team in ctx, the admin name and
// (teams mode, platform token) the platform user id.
func directUploadCaller(ctx context.Context) (team int64, user string, userID int64) {
	if t, ok := tenant.From(ctx); ok {
		team = t.ID
	}
	if ws, ok := authsrv.GetWorkspace(ctx); ok {
		userID = ws.UserID
	}
	return team, authsrv.GetAdminUsername(ctx), userID
}

// bindCaller refuses a token minted for another kind of upload, another team or another user.
func (c directUploadClaims) bindCaller(ctx context.Context, kind string) error {
	if c.Kind != kind {
		return errUploadTokenKind
	}
	team, user, userID := directUploadCaller(ctx)
	if c.Team != team || c.User != user || c.UserID != userID {
		return errUploadTokenCaller
	}
	return nil
}
