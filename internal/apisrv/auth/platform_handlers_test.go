package auth

import (
	"bytes"
	"context"
	"reflect"
	"testing"

	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// With teams mode off (no control plane) every platform RPC answers Unimplemented, as before.
func TestPlatformRPCsOffWithoutControlPlane(t *testing.T) {
	s := &Server{}
	ctx := context.Background()
	calls := map[string]func() error{
		"SignUp":          func() error { _, err := s.SignUp(ctx, &auth.SignUpRequest{}); return err },
		"JoinLinkInfo":    func() error { _, err := s.JoinLinkInfo(ctx, &auth.JoinLinkInfoRequest{}); return err },
		"JoinTeam":        func() error { _, err := s.JoinTeam(ctx, &auth.JoinTeamRequest{}); return err },
		"ConfirmJoinCode": func() error { _, err := s.ConfirmJoinCode(ctx, &auth.ConfirmJoinCodeRequest{}); return err },
		"CheckTeamSlug":   func() error { _, err := s.CheckTeamSlug(ctx, &auth.CheckTeamSlugRequest{}); return err },
		"VerifyEmail": func() error {
			_, err := s.VerifyEmail(ctx, &auth.VerifyEmailRequest{Challenge: hsChallenge})
			return err
		},
		"ResendVerification": func() error { _, err := s.ResendVerification(ctx, &auth.ResendVerificationRequest{}); return err },
		"SignIn":             func() error { _, err := s.SignIn(ctx, &auth.SignInRequest{}); return err },
		"IssueHandoff": func() error {
			_, err := s.IssueHandoff(ctx, &auth.IssueHandoffRequest{Challenge: hsChallenge})
			return err
		},
		"ExchangeHandoff": func() error {
			_, err := s.ExchangeHandoff(ctx, &auth.ExchangeHandoffRequest{Verifier: hsVerifier})
			return err
		},
		"ExchangeOperatorEntry": func() error {
			_, err := s.ExchangeOperatorEntry(ctx, &auth.ExchangeOperatorEntryRequest{Verifier: hsVerifier})
			return err
		},
		"SignOut": func() error { _, err := s.SignOut(ctx, &auth.SignOutRequest{}); return err },
		"RefreshTeamSession": func() error {
			_, err := s.RefreshTeamSession(ctx, &auth.RefreshTeamSessionRequest{})
			return err
		},
		"RequestPasswordReset": func() error { _, err := s.RequestPasswordReset(ctx, &auth.RequestPasswordResetRequest{}); return err },
		"ResetPassword":        func() error { _, err := s.ResetPassword(ctx, &auth.ResetPasswordRequest{}); return err },
		"GetInvite":            func() error { _, err := s.GetInvite(ctx, &auth.GetInviteRequest{}); return err },
		"AcceptInvite": func() error {
			_, err := s.AcceptInvite(ctx, &auth.AcceptInviteRequest{Challenge: hsChallenge})
			return err
		},
		"ListMyTeams":         func() error { _, err := s.ListMyTeams(ctx, &auth.ListMyTeamsRequest{}); return err },
		"EnterWorkspace":      func() error { _, err := s.EnterWorkspace(ctx, &auth.EnterWorkspaceRequest{}); return err },
		"CreateTeam":          func() error { _, err := s.CreateTeam(ctx, &auth.CreateTeamRequest{}); return err },
		"GetSignInOptions":    func() error { _, err := s.GetSignInOptions(ctx, &auth.GetSignInOptionsRequest{}); return err },
		"ExchangeSignInCode":  func() error { _, err := s.ExchangeSignInCode(ctx, &auth.ExchangeSignInCodeRequest{}); return err },
		"IssueRootSignInCode": func() error { _, err := s.IssueRootSignInCode(ctx, &auth.IssueRootSignInCodeRequest{}); return err },
		"SetTeamLogo":         func() error { _, err := s.SetTeamLogo(ctx, &auth.SetTeamLogoRequest{}); return err },
		"GetTeamCard":         func() error { _, err := s.GetTeamCard(ctx, &auth.GetTeamCardRequest{}); return err },
	}
	for name, call := range calls {
		if c := status.Code(call()); c != codes.Unimplemented {
			t.Errorf("%s with teams mode off = %v, want Unimplemented", name, c)
		}
	}
}

// The additive entry RPCs are explicit server methods, and their generated handlers take the same
// unary interceptor path as the established RPC beside each one in AuthService.
func TestAdditiveEntryRPCsUseNeighbourInterceptorPath(t *testing.T) {
	s := &Server{}
	methods := map[string]grpc.MethodDesc{}
	for _, method := range auth.AuthService_ServiceDesc.Methods {
		methods[method.MethodName] = method
	}

	cases := []struct {
		name   string
		reason string
	}{
		{name: "ExchangeHandoff", reason: "removed"},
		{name: "ExchangeOperatorEntry", reason: "teams mode is off"},
		{name: "ListMyTeams", reason: "teams mode is off"},
		{name: "EnterWorkspace", reason: "workspace entry is not implemented"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			method, ok := methods[tc.name]
			if !ok {
				t.Fatalf("%s is not registered", tc.name)
			}
			intercepted := false
			_, err := method.Handler(s, context.Background(), func(any) error { return nil },
				func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
					intercepted = true
					if want := "/auth.AuthService/" + tc.name; info.FullMethod != want {
						t.Errorf("full method = %q, want %q", info.FullMethod, want)
					}
					return handler(ctx, req)
				})
			if !intercepted {
				t.Fatal("unary interceptor was bypassed")
			}
			st := status.Convert(err)
			if st.Code() != codes.Unimplemented || st.Message() != tc.reason {
				t.Fatalf("answer = %s %q, want Unimplemented %q", st.Code(), st.Message(), tc.reason)
			}
		})
	}
}

// TestTeamsOffEntryAnswersByteForByte: with teams mode off (prod) the entry RPCs E1 changed answer
// exactly as before, whatever the request carries (a brand, a bad brand, a code, a link): no
// response, and the error's wire status is the same bytes {code 12, "teams mode is off"}.
func TestTeamsOffEntryAnswersByteForByte(t *testing.T) {
	want := []byte("\x08\x0c\x12\x11teams mode is off")
	s := &Server{}
	ctx := context.Background()
	brand := &pb_admin.TeamBrand{BrandName: "Acme", LegalAddress: []string{"1 Road"}, ContactEmail: "a@acme.io", Website: "acme.io"}
	badBrand := &pb_admin.TeamBrand{BrandName: "a\nb", Website: "localhost"}
	type answer struct {
		resp proto.Message
		err  error
	}
	calls := map[string]func() answer{
		"SignUp": func() answer {
			r, err := s.SignUp(ctx, &auth.SignUpRequest{})
			return answer{r, err}
		},
		"SignUp with a brand": func() answer {
			r, err := s.SignUp(ctx, &auth.SignUpRequest{Email: "a@acme.io", Password: "pw-123456789", TeamName: "Acme",
				TeamSlug: "acme", TermsAccepted: true, Brand: brand})
			return answer{r, err}
		},
		"SignUp with a bad brand": func() answer {
			r, err := s.SignUp(ctx, &auth.SignUpRequest{TeamSlug: "acme", Brand: badBrand})
			return answer{r, err}
		},
		"VerifyEmail": func() answer {
			r, err := s.VerifyEmail(ctx, &auth.VerifyEmailRequest{Challenge: hsChallenge})
			return answer{r, err}
		},
		"VerifyEmail by code": func() answer {
			r, err := s.VerifyEmail(ctx, &auth.VerifyEmailRequest{Email: "a@acme.io", Code: "123456", Challenge: hsChallenge})
			return answer{r, err}
		},
		"VerifyEmail by link": func() answer {
			r, err := s.VerifyEmail(ctx, &auth.VerifyEmailRequest{Token: "abc", Challenge: hsChallenge})
			return answer{r, err}
		},
		"CreateTeam with a brand": func() answer {
			r, err := s.CreateTeam(ctx, &auth.CreateTeamRequest{TeamName: "Acme", TeamSlug: "acme", Brand: brand})
			return answer{r, err}
		},
		"CreateTeam with a bad brand": func() answer {
			r, err := s.CreateTeam(ctx, &auth.CreateTeamRequest{Brand: badBrand})
			return answer{r, err}
		},
	}
	for name, call := range calls {
		a := call()
		if a.resp != nil && !reflect.ValueOf(a.resp).IsNil() {
			t.Errorf("%s: response %v, want none", name, a.resp)
		}
		st, ok := status.FromError(a.err)
		if !ok {
			t.Fatalf("%s: %v is not a status error", name, a.err)
		}
		got, err := proto.MarshalOptions{Deterministic: true}.Marshal(st.Proto())
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s: wire status %q, want %q", name, got, want)
		}
		if a.err.Error() != "rpc error: code = Unimplemented desc = teams mode is off" {
			t.Errorf("%s: error text %q", name, a.err.Error())
		}
	}
}

// A nil receiver guarantees a retired transport cannot reach the store or a limiter.
func TestMemberTransfersRemoved(t *testing.T) {
	var s *Server
	_, issue := s.IssueHandoff(t.Context(), nil)
	_, exchange := s.ExchangeHandoff(t.Context(), nil)
	_, bridge := s.IssueRootSignInCode(t.Context(), nil)
	for name, err := range map[string]error{"issue": issue, "exchange": exchange, "bridge": bridge} {
		if status.Code(err) != codes.Unimplemented || status.Convert(err).Message() != "removed" {
			t.Errorf("%s: %v", name, err)
		}
	}
}
