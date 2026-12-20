package platformauth

import (
	"context"
	"errors"
	"strconv"
	"time"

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

// AddMyEmail sends the add-email code to a new address. {} also when the address belongs to another
// account or is over its hourly cap (no letter then): the answer never tells which.
func (s *Service) AddMyEmail(ctx context.Context, token string, req *auth.AddMyEmailRequest) (*auth.AddMyEmailResponse, error) {
	c, err := s.me(ctx, token)
	if err != nil {
		return nil, err
	}
	email, err := NormalizeEmail(req.GetEmail())
	if err != nil {
		return nil, errBadEmailStatus()
	}
	if !s.profileWrite.Allow(c.key()) {
		return nil, errTooManyAttempts()
	}
	now := s.now()
	sent, err := s.d.Store.RequestEmailAdd(ctx, platformstore.EmailAddRequest{
		UserID:     c.UserID,
		Email:      email,
		Now:        now,
		MaxPerHour: MaxLettersPerEmailHr,
		Letter:     s.letter(platformstore.PurposeEmailAdd, email, EmailAddTTL, now),
	})
	switch {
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

// ConfirmMyEmail checks the add-email code; the right one makes its address the account's
// confirmed email. Answers the profile as it now is.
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
	_, err = s.d.Store.ConfirmEmailAdd(ctx, platformstore.EmailAddConfirm{
		UserID: c.UserID, Now: now, AttemptKey: a.AttemptKey, Policy: a.Policy, Match: a.Match,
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
	s.audit(ctx, c.UserID, c.TeamID, "email_added", nil)
	p, err := s.profile(ctx, c.UserID)
	if err != nil {
		return nil, err
	}
	return &auth.ConfirmMyEmailResponse{Profile: p}, nil
}
