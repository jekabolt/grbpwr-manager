package platformauth

import (
	"testing"

	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func (f *flow) sessionCount() int {
	f.t.Helper()
	var n int
	if err := f.st.DB().Get(&n, `SELECT COUNT(*) FROM user_session`); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// statusBytes is the wire form of a refusal: what the gateway turns into the JSON body.
func statusBytes(t *testing.T, err error) []byte {
	t.Helper()
	b, merr := proto.Marshal(status.Convert(err).Proto())
	if merr != nil {
		t.Fatal(merr)
	}
	return b
}

func TestTeamPasswordTargetRemoved(t *testing.T) {
	f := newFlow(t)
	seedProfiles(t, f)
	n := f.sessionCount()
	for _, password := range []string{"wrong", profPassword} {
		r, err := f.svc.SignIn(ctxFrom(entryIP, "prof-alpha"), &auth.SignInRequest{Target: auth.SignInTarget_SIGN_IN_TARGET_TEAM, Login: "prof-anna", Password: password})
		wantCode(t, err, codes.InvalidArgument, "team target")
		if r.GetToken() != "" || f.sessionCount() != n || f.count("SELECT COUNT(*) FROM auth_attempt") != 0 {
			t.Fatal("removed target touched sign-in state")
		}
	}
}
