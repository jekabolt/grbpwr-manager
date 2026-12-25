package platformstore

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
)

// ValidChallenge: 64 lowercase hex, a sha256 written the way VerifierMatches compares it.
func ValidChallenge(v string) bool {
	if len(v) != 64 {
		return false
	}
	for i := 0; i < len(v); i++ {
		if c := v[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ValidVerifier: 43–128 characters of A–Z a–z 0–9 - . _ ~ (a PKCE code_verifier); the page's is 32
// random bytes in base64url, 43 characters.
func ValidVerifier(v string) bool {
	if len(v) < 43 || len(v) > 128 {
		return false
	}
	for i := 0; i < len(v); i++ {
		switch c := v[i]; {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '.', c == '_', c == '~':
		default:
			return false
		}
	}
	return true
}

// VerifierMatches reports, in constant time, whether challenge (hex sha256, as stored in code_hash)
// is the hash of verifier. A malformed verifier or challenge (an empty one too) never matches.
func VerifierMatches(challenge, verifier string) bool {
	if !ValidVerifier(verifier) || !ValidChallenge(challenge) {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	return subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(challenge)) == 1
}
