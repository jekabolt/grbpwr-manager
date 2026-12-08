package httpapi

import "testing"

func TestAuthGRPCLimitAndRouting(t *testing.T) {
	if grpcAuthMaxRecvMsgSize != 4<<20 || grpcAuthMaxSendMsgSize != 4<<20 {
		t.Fatalf("auth limits = recv %d send %d, want 4 MiB", grpcAuthMaxRecvMsgSize, grpcAuthMaxSendMsgSize)
	}
	if grpcMaxRecvMsgSize < 50<<20 || grpcMaxSendMsgSize < 50<<20 {
		t.Fatalf("non-auth upload limits shrank: recv %d send %d", grpcMaxRecvMsgSize, grpcMaxSendMsgSize)
	}
	for _, path := range []string{"/auth.AuthService/SignIn", "/auth.AuthService/VerifyEmail"} {
		if !authGRPCPath(path) {
			t.Errorf("auth path %q was not isolated", path)
		}
	}
	for _, path := range []string{"/admin.AdminService/UploadProductImage", "/frontend.FrontendService/ListProducts", "/auth.Other/SignIn"} {
		if authGRPCPath(path) {
			t.Errorf("non-auth path %q was sent to the auth server", path)
		}
	}
}
