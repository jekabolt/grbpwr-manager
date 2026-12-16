package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestRedactVoiceDecodeError(t *testing.T) {
	secret := "UklGRiQAAABXQVZF!!!"
	decode := status.Errorf(codes.InvalidArgument, "%v", "proto: (line 1:11): invalid value for bytes field audio: \""+secret+"\"")
	run := func(path string, err error) string {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, nil)
		redactVoiceDecodeError(context.Background(), runtime.NewServeMux(), &runtime.JSONPb{}, rec, req, err)
		return rec.Body.String()
	}
	if body := run(voiceGatewayPath, decode); strings.Contains(body, secret) || !strings.Contains(body, "recording could not be read") {
		t.Fatalf("voice decode error not redacted: %s", body)
	}
	if body := run(voiceGatewayPath, status.Error(codes.InvalidArgument, "recording is too short")); !strings.Contains(body, "recording is too short") {
		t.Fatalf("handler's own error changed: %s", body)
	}
	if body := run("/api/admin/other", decode); !strings.Contains(body, secret) {
		t.Fatalf("other paths must be untouched: %s", body)
	}
}
