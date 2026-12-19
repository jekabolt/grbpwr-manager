package oauthflow

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

// A provider flow started on a team's address (accounts-flow S4): a sign-in there (target=signin
// with team=<slug>) and a join link (target=join_link with team, link and terms_accepted). Both
// keep the root result page — the sign-in code never goes to a team host — and keep the team in
// the state row only (ReturnSlug): the callback reads it from there, never from the request.

// TeamFlow is the identity service's side of the team-address flows (platformauth.Service).
type TeamFlow interface {
	// OAuthTeam is the live team of an address; tenant.ErrNotFound when there is none.
	OAuthTeam(ctx context.Context, slug string) (tenant.Team, error)
	// OAuthJoinLink: nil while link is the team's live join link, else
	// platformstore.ErrJoinLinkInvalid.
	OAuthJoinLink(ctx context.Context, teamID int64, link string) error
	// CompleteProviderSignInOnTeam is CompleteProviderSignIn whose code enters the team for a live
	// member (a plain sign-in for anyone else).
	CompleteProviderSignInOnTeam(ctx context.Context, slug string, in platformstore.ProviderSignIn) (code, key string)
	// JoinWithProvider signs in (or up) and joins by the link: exactly one of code and key is
	// non-empty, state (already_member, joined, pending) goes with the code.
	JoinWithProvider(ctx context.Context, slug, link, termsVersion string, in platformstore.ProviderSignIn) (code, state, key string)
}

// startOnTeam checks a team-address start and fills st: the team by its address, the origin
// against that team's host (before the link is looked at, so a foreign page cannot probe links),
// then for a join link the link and the terms tick. false when it answered already. An address
// that names no team answers the foreign-origin 403, so the start does not tell them apart.
func (h *Handler) startOnTeam(w http.ResponseWriter, r *http.Request, provider, origin string, form url.Values,
	st *platformstore.OAuthState) bool {
	ctx := r.Context()
	slug := strings.ToLower(strings.TrimSpace(form.Get("team")))
	if !hostLabel(slug) {
		plain(w, http.StatusBadRequest, "team required")
		return false
	}
	link := ""
	if st.Target == platformstore.OAuthTargetJoinLink {
		link = strings.TrimSpace(form.Get("link"))
		if link == "" || len(link) > maxTokenLen {
			plain(w, http.StatusBadRequest, "link required")
			return false
		}
	}
	team, err := h.d.Flow.OAuthTeam(ctx, slug)
	if errors.Is(err, tenant.ErrNotFound) {
		plain(w, http.StatusForbidden, "origin not allowed")
		return false
	}
	if err != nil {
		slog.Default().ErrorContext(ctx, "oauth: start: team lookup failed", slog.String("err", err.Error()))
		h.fail(w, r, provider, outInternal)
		return false
	}
	if team.ID <= 0 || !hostLabel(team.Slug) || !h.d.Origins.OriginAllowed(origin, team, false) {
		plain(w, http.StatusForbidden, "origin not allowed")
		return false
	}
	st.ReturnSlug = team.Slug
	if st.Target != platformstore.OAuthTargetJoinLink {
		return true
	}
	// Terms on every join link: the start cannot know whether the provider's account exists yet,
	// and a new one is made under them.
	if terms, _ := strconv.ParseBool(strings.TrimSpace(form.Get("terms_accepted"))); !terms {
		plain(w, http.StatusBadRequest, "terms_required")
		return false
	}
	if err := h.d.Flow.OAuthJoinLink(ctx, team.ID, link); errors.Is(err, platformstore.ErrJoinLinkInvalid) {
		h.fail(w, r, provider, outInviteGone)
		return false
	} else if err != nil {
		slog.Default().ErrorContext(ctx, "oauth: start: join link lookup failed", slog.String("err", err.Error()))
		h.fail(w, r, provider, outInternal)
		return false
	}
	st.JoinLink = link
	st.TermsVersion = h.d.Flow.TermsVersion()
	return true
}

// completeJoinLink is a join link's completion, from the spent state row only.
func (h *Handler) completeJoinLink(ctx context.Context, row platformstore.OAuthState, in platformstore.ProviderSignIn) (code, state, key string) {
	if !hostLabel(row.ReturnSlug) || row.JoinLink == "" || row.TermsVersion == "" {
		return "", "", KeyTryAgain
	}
	return h.d.Flow.JoinWithProvider(ctx, row.ReturnSlug, row.JoinLink, row.TermsVersion, in)
}

// joinFragment is the &join= of a join link's result: one of the three states, else nothing.
func joinFragment(state string) string {
	switch state {
	case string(platformstore.JoinAlreadyMember), string(platformstore.JoinJoined), string(platformstore.JoinPending):
		return "&join=" + state
	default:
		return ""
	}
}
