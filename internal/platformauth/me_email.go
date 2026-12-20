package platformauth

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/middleware"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Add an email to an account that has none (accounts-flow P): a code to the new address, then the
// typed code writes it, confirmed. An account with an email never changes it here.

// EmailAddTTL is how long an add-email code lives.
const EmailAddTTL = time.Hour

// Add-email answers. Built per call: the gate counts package-level values.
func errEmailSet() error       { return status.Error(codes.FailedPrecondition, "email_set") }
func errEmailTaken() error     { return status.Error(codes.AlreadyExists, "email_taken") }
func errBadEmailStatus() error { return status.Error(codes.InvalidArgument, KeyBadEmail) }
func errPasswordRequired() error {
	return status.Error(codes.FailedPrecondition, "password_required")
}

// AddMyEmail sends the add-email code to a new address. {} also when the address belongs to another
// account or is over its hourly cap (no letter then): the answer never tells which.
//
// The account's current password comes with it (the attempt buckets of ChangeMyPassword): an
// address added here can reset the password, so a session alone, taken from its device, must not
// add one. An account without a password answers password_required (set one first). The code is
// bound to the requesting device: ConfirmMyEmail takes it only from that device chain.
func (s *Service) AddMyEmail(ctx context.Context, token string, req *auth.AddMyEmailRequest) (*auth.AddMyEmailResponse, error) {
	c, err := s.me(ctx, token)
	if err != nil {
		return nil, err
	}
	email, err := NormalizeEmail(req.GetEmail())
	if err != nil {
		return nil, errBadEmailStatus()
	}
	current := req.GetCurrentPassword()
	if len(current) > MaxPasswordLen {
		return nil, errWrongPassword()
	}
	// PBKDF2 is the expensive step: the account's password bucket and the sign-in IP bucket first.
	if !s.profileWrite.Allow(c.key()) || !s.passwordChange.Allow(c.key()) ||
		!s.signInIP.Allow(middleware.GetClientIP(ctx)) {
		return nil, errTooManyAttempts()
	}
	p, err := s.d.Store.Profile(ctx, c.UserID)
	if errors.Is(err, platformstore.ErrUserNotFound) {
		return nil, errAuth()
	}
	if err != nil {
		s.log(ctx, "read profile", err)
		return nil, errInternal()
	}
	if p.Email != "" {
		return nil, errEmailSet()
	}
	if !p.PasswordSet {
		return nil, errPasswordRequired()
	}
	if !s.passwordOK(current, p.PasswordHash) {
		s.audit(ctx, c.UserID, c.TeamID, "email_add_failed", nil)
		return nil, errWrongPassword()
	}
	now := s.now()
	sent, err := s.d.Store.RequestEmailAdd(ctx, platformstore.EmailAddRequest{
		UserID:     c.UserID,
		Email:      email,
		Now:        now,
		MaxPerHour: MaxLettersPerEmailHr,
		Letter:     s.letter(platformstore.PurposeEmailAdd, email, EmailAddTTL, now),
		Chain:      c.Chain,
		// The row lock makes the check above binding: the hash it matched is still the stored one.
		Verify: func(stored string, set bool) error {
			if !set || stored != p.PasswordHash {
				return errPasswordMoved
			}
			return nil
		},
	})
	switch {
	case errors.Is(err, platformstore.ErrPasswordMismatch):
		return nil, errWrongPassword()
	case errors.Is(err, platformstore.ErrEmailPresent):
		return nil, errEmailSet()
	case errors.Is(err, platformstore.ErrUserNotFound):
		return nil, errAuth()
	case err != nil:
		s.log(ctx, "add email", err)
		return nil, errInternal()
	}
	s.audit(ctx, c.UserID, c.TeamID, "email_add_requested", map[string]string{"sent": strconv.FormatBool(sent)})
	return &auth.AddMyEmailResponse{}, nil
}

// ConfirmMyEmail checks the add-email code; the right one, typed on the device that asked for it,
// makes its address the account's confirmed email and signs out every other device. Answers the
// profile as it now is.
func (s *Service) ConfirmMyEmail(ctx context.Context, token string, req *auth.ConfirmMyEmailRequest) (*auth.ConfirmMyEmailResponse, error) {
	c, err := s.me(ctx, token)
	if err != nil {
		return nil, err
	}
	_, code, err := s.codeInput(ctx, "", req.GetCode())
	if err != nil {
		return nil, err
	}
	now := s.now()
	account := "u:" + strconv.FormatInt(c.UserID, 10)
	a := s.codeAttempt(ctx, platformstore.PurposeEmailAdd, account, "", code, now)
	added, err := s.d.Store.ConfirmEmailAdd(ctx, platformstore.EmailAddConfirm{
		UserID: c.UserID, Chain: c.Chain, Live: s.liveness(now), Now: now,
		AttemptKey: a.AttemptKey, Policy: a.Policy, Match: a.Match,
	})
	switch {
	case errors.Is(err, platformstore.ErrTokenInvalid):
		return nil, errCode()
	case errors.Is(err, platformstore.ErrEmailTaken):
		return nil, errEmailTaken()
	case errors.Is(err, platformstore.ErrEmailPresent):
		return nil, errEmailSet()
	case errors.Is(err, platformstore.ErrUserNotFound):
		return nil, errAuth()
	case err != nil:
		s.log(ctx, "confirm email", err)
		return nil, errInternal()
	}
	// credential_gen moved: drop the cached legacy generation of the handle with the sessions.
	if s.d.Hooks.CredentialsRevoked != nil {
		s.d.Hooks.CredentialsRevoked(ctx, added.Handle, added.SIDs)
	} else if len(added.SIDs) > 0 && s.d.Hooks.SessionsRevoked != nil {
		s.d.Hooks.SessionsRevoked(ctx, added.SIDs)
	}
	s.audit(ctx, c.UserID, c.TeamID, "email_added", map[string]string{"signed_out": strconv.Itoa(added.Devices)})
	p, err := s.profile(ctx, c.UserID)
	if err != nil {
		return nil, err
	}
	return &auth.ConfirmMyEmailResponse{Profile: p}, nil
}
