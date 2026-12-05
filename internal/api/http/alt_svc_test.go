package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestEveryResponseClearsAltSvc(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusUnauthorized, http.StatusInternalServerError} {
		h := altSvcClear(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
		}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/content/image", nil))
		if got := rec.Header().Get("Alt-Svc"); got != "clear" {
			t.Fatalf("status %d: Alt-Svc = %q, want clear", status, got)
		}
	}
}
