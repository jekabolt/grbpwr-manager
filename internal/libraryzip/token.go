package libraryzip

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

var (
	ErrTokenInvalid = errors.New("invalid library folder zip token")
	ErrTokenExpired = errors.New("expired library folder zip token")
)

type Claims struct {
	FolderID   int   `json:"f"`
	AdminID    int   `json:"a"`
	TeamID     int64 `json:"t"`
	Branches   uint8 `json:"b"`
	FullAccess bool  `json:"s,omitempty"`
	Expires    int64 `json:"e"`
}

type Signer struct{ key []byte }

func NewSigner(secret string) (*Signer, error) {
	if strings.TrimSpace(secret) == "" {
		return nil, errors.New("library folder zip token secret is empty: set PATTERN_TOKEN_PEPPER")
	}
	return &Signer{key: []byte(secret)}, nil
}

func (s *Signer) signature(body string) []byte {
	mac := hmac.New(sha256.New, s.key)
	_, _ = mac.Write([]byte("library-folder-zip|" + body))
	return mac.Sum(nil)
}

func validClaims(c Claims) bool {
	return c.FolderID > 0 && c.AdminID >= 0 && c.TeamID > 0 && c.Branches > 0 && c.Branches&^uint8(3) == 0 && c.Expires > 0
}

func (s *Signer) Sign(c Claims) (string, error) {
	if !validClaims(c) {
		return "", fmt.Errorf("%w: invalid claims", ErrTokenInvalid)
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("marshal library folder zip token: %w", err)
	}
	body := "v1." + base64.RawURLEncoding.EncodeToString(raw)
	return body + "." + base64.RawURLEncoding.EncodeToString(s.signature(body)), nil
}

func (s *Signer) parse(token string) (Claims, error) {
	var c Claims
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != "v1" {
		return c, ErrTokenInvalid
	}
	body := parts[0] + "." + parts[1]
	got, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(got) != sha256.Size || !hmac.Equal(got, s.signature(body)) {
		return c, ErrTokenInvalid
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || json.Unmarshal(raw, &c) != nil || !validClaims(c) {
		return Claims{}, ErrTokenInvalid
	}
	// Canonical JSON/base64 spelling keeps rate-limit and audit keys from acquiring aliases.
	canonical, err := s.Sign(c)
	if err != nil || canonical != token {
		return Claims{}, ErrTokenInvalid
	}
	return c, nil
}

func (s *Signer) Verify(token string, now time.Time) (Claims, error) {
	c, err := s.parse(token)
	if err != nil {
		return Claims{}, err
	}
	if !now.UTC().Before(time.Unix(c.Expires, 0).UTC()) {
		return Claims{}, ErrTokenExpired
	}
	return c, nil
}

// TokenTeam verifies the signature without applying expiry. The tenant edge needs the signed team
// first; the handler then distinguishes a valid-but-expired token (410) from a bad token (403).
func (s *Signer) TokenTeam(token string) (int64, bool) {
	c, err := s.parse(token)
	return c.TeamID, err == nil
}
