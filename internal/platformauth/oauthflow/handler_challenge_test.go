package oauthflow

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/platformauth/oauth/oauthtest"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// A flow that ends in a sign-in code needs the starting page's challenge: without one (or with a
// malformed one) the start answers 400 and stores nothing; with one, the row keeps it and the
// callback binds the minted code to it before the code leaves the server. A bind that fails ends
// the flow on the result page with no code in the address. A Google connect needs none.
func TestStartNeedsThePagesChallenge(t *testing.T) {
	r := newRig(t, true, false)
	for _, body := range []string{"target=signin&challenge=", "target=signin&challenge=" + strings.Repeat("c", 63),
		"target=signin&challenge=" + strings.Repeat("C", 64), "target=signin&challenge=" + strings.Repeat("z", 64)} {
		rec := r.serve(formReq(http.MethodPost, "/google/start", body, rootOrigin))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "challenge required") {
			t.Fatalf("%q: %d %q, want 400 challenge required", body, rec.Code, rec.Body.String())
		}
	}
	if len(r.flow.created) != 0 {
		t.Fatalf("a start without a challenge stored %d rows", len(r.flow.created))
	}
	own := strings.Repeat("ab", 32)
	r.start(t, "google", "target=signin&challenge="+own, rootOrigin)
	if row := r.flow.lastCreated(t); row.Challenge != own {
		t.Fatalf("the row keeps challenge %q, want the page's", row.Challenge)
	}
}

func TestCallbackBindsTheCodeToTheRow(t *testing.T) {
	r := newRig(t, true, false)
	hd := "example.com"
	claims := oauthtest.DefaultClaims("https://accounts.google.com", "google-client")
	claims.HostedDomain = &hd
	r.idp.SetClaims(claims)
	own := strings.Repeat("0f", 32)
	rec, cookie := r.start(t, "google", "target=signin&challenge="+own, rootOrigin)
	code, state := r.authorize(t, rec.Header().Get("Location"))
	wantResult(t, r.serve(googleCallback(code, state, cookie)), "code="+r.flow.code)
	if len(r.flow.binds) != 1 || r.flow.binds[0] != (bindCall{code: r.flow.code, challenge: own}) {
		t.Fatalf("binds %+v, want the minted code with the row's challenge", r.flow.binds)
	}

	// The bind refuses (a row from before challenges, a code that is not this flow's): no code out.
	r.flow.bindErr = platformstore.ErrTokenInvalid
	rec, cookie = r.start(t, "google", "target=signin", rootOrigin)
	code, state = r.authorize(t, rec.Header().Get("Location"))
	cb := r.serve(googleCallback(code, state, cookie))
	wantResult(t, cb, "error=expired")
	if strings.Contains(cb.Header().Get("Location"), r.flow.code) {
		t.Fatal("an unbound code left the server")
	}
	r.flow.bindErr = errors.New("db down")
	rec, cookie = r.start(t, "google", "target=signin", rootOrigin)
	code, state = r.authorize(t, rec.Header().Get("Location"))
	if loc := r.serve(googleCallback(code, state, cookie)).Header().Get("Location"); strings.Contains(loc, "code=") {
		t.Fatalf("a failed bind still answered a code: %q", loc)
	}

	// A completion's refusal key is not bound (there is no code).
	r.flow.bindErr, r.flow.key = nil, "disabled"
	n := len(r.flow.binds)
	rec, cookie = r.start(t, "google", "target=signin", rootOrigin)
	code, state = r.authorize(t, rec.Header().Get("Location"))
	wantResult(t, r.serve(googleCallback(code, state, cookie)), "error=disabled")
	if len(r.flow.binds) != n {
		t.Fatal("a refused completion was bound")
	}
}
