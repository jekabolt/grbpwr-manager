package platformstore_test

import (
	"crypto/sha256"
	"encoding/hex"
)

// hsVerifier and hsChallenge are the browser's pair a test binds its hand-off codes with: every
// hand-off is issued with a challenge and spent only with its verifier.
const hsVerifier = "test-browser-verifier-0123456789-abcdefghijklmnop"

var hsChallenge = func() string {
	sum := sha256.Sum256([]byte(hsVerifier))
	return hex.EncodeToString(sum[:])
}()
