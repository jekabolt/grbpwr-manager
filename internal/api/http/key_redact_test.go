package httpapi

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/apisrv/apierr"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A provider key never comes back in an error (PR #172 review): the gateway decodes the body before
// the call reaches the server and its guard, and the decoder's own error text quotes the token it
// choked on. Through the PRODUCTION admin mux, with a made-up marker in place of a key: no decode
// failure carries it in the answer or the log, whatever the body's shape; the server's own refusals
// still come through with their words.

const keyMarker = "MARKER-not-a-key-7f3a9c"

type keyStub struct {
	pb_admin.UnimplementedAdminServiceServer
	calls int
}

func (s *keyStub) SetAiProviderKey(_ context.Context, req *pb_admin.SetAiProviderKeyRequest) (*pb_admin.SetAiProviderKeyResponse, error) {
	s.calls++
	if len(req.GetValue()) > 8 {
		return nil, apierr.Invalid(entity.NewFieldViolation("value", "key_too_long", "", "shorter"))
	}
	if req.GetValue() == "plain" {
		return nil, status.Error(codes.InvalidArgument, "refused without a field") // replaced: no detail
	}
	return &pb_admin.SetAiProviderKeyResponse{}, nil
}

func TestProviderKeyBodyNeverEchoed(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	stub := &keyStub{}
	mux := newAdminServeMux()
	if err := pb_admin.RegisterAdminServiceHandlerServer(context.Background(), mux, stub); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	put := func(path, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPut, ts.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	const path = "/api/admin/ai/providers/openai/key"

	for _, body := range []string{
		`"` + keyMarker + `"`,                      // a string in place of the object
		`["` + keyMarker + `"]`,                    // an array
		`{"value":["` + keyMarker + `"]}`,          // the field as an array
		`{"value":{"v":"` + keyMarker + `"}}`,      // the field as an object
		`{"value":"` + keyMarker,                   // cut short
		`{"kind":"api","value":"` + keyMarker + ``, // cut short after the kind
		`{"value":"` + keyMarker + `","valu":1}`,   // an unknown field next to it
		`{"value":"` + keyMarker + `" "kind":"api"}`,
		`{"kind":"` + keyMarker + `"x}`,
		`{"value":` + keyMarker + `}`, // unquoted
	} {
		code, got := put(path, body)
		if code != http.StatusBadRequest {
			t.Errorf("body %d chars: status %d, want 400", len(body), code)
		}
		if strings.Contains(got, keyMarker) || strings.Contains(got, keyMarker[:12]) {
			t.Errorf("a decode error carried the key (body %d chars)", len(body))
		}
		if !strings.Contains(got, errKeyBodyUnreadable) {
			t.Errorf("a decode error answered something else than %q (body %d chars)", errKeyBodyUnreadable, len(body))
		}
	}
	if stub.calls != 0 {
		t.Fatalf("an undecodable body reached the server %d times", stub.calls)
	}

	// The server's refusals keep their words; a refusal without a field detail is replaced as well.
	if code, got := put(path, `{"kind":"api","value":"`+keyMarker+`"}`); code != http.StatusBadRequest ||
		!strings.Contains(got, "key_too_long") || strings.Contains(got, keyMarker) {
		t.Errorf("server refusal: %d, kept its reason: %t", code, strings.Contains(got, "key_too_long"))
	}
	if _, got := put(path, `{"kind":"api","value":"plain"}`); !strings.Contains(got, errKeyBodyUnreadable) {
		t.Error("an InvalidArgument without a field detail on the key route came through")
	}
	if code, _ := put(path, `{"kind":"api","value":"ok"}`); code != http.StatusOK {
		t.Errorf("a good body: status %d", code)
	}

	// Another route keeps the decoder's text: only the key method is rewritten.
	if _, got := put("/api/admin/ai/defaults", `"`+keyMarker+`"`); strings.Contains(got, errKeyBodyUnreadable) {
		t.Error("another route's decode error was rewritten")
	}

	if strings.Contains(logs.String(), keyMarker) {
		t.Fatal("the key reached the log")
	}
}
