package platformauth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"testing"
	"time"
)

func (f *flow) tokenExp(tok string) time.Time {
	f.t.Helper()
	jt, err := f.svc.d.JWT.Decode(tok)
	if err != nil {
		f.t.Fatal(err)
	}
	return jt.Expiration()
}

func (f *flow) sessionParent(sid string) string {
	f.t.Helper()
	var p []string
	if err := f.st.DB().Select(&p, `SELECT COALESCE(parent_sid, '') FROM user_session WHERE sid = ?`, sid); err != nil || len(p) != 1 {
		f.t.Fatalf("session %s: %v %v", sid, p, err)
	}
	return p[0]
}

// pkce is a page's random verifier (it stays in the browser's cookie) and the challenge it sends.
func pkce(t *testing.T) (verifier, challenge string) {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	verifier = base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, hex.EncodeToString(sum[:])
}
