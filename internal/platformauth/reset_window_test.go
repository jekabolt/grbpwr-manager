package platformauth

import (
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// A reset link lives at least as long as the window its letter is counted in: a cap still full of
// letters whose links had died would leave the person no live link until the window moved on.
func TestResetLinkOutlivesItsCapWindow(t *testing.T) {
	if ResetTTL < platformstore.ResetLetterWindow {
		t.Fatalf("ResetTTL %v is shorter than the reset letters' cap window %v", ResetTTL, platformstore.ResetLetterWindow)
	}
}
