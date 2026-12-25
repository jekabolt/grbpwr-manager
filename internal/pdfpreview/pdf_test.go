package pdfpreview

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPDFBytes(t *testing.T) {
	for _, body := range []string{"", "%PD", "text", "<html>%PDF-", "%PDF-1.6"} {
		w := httptest.NewRecorder()
		ok := Write(w, io.NopCloser(strings.NewReader(body)), int64(len(body)))
		if ok != (body == "%PDF-1.6") {
			t.Fatal("unexpected preview decision")
		}
		if ok && (w.Body.String() != body || w.Header().Get("Content-Disposition") != "attachment" || w.Header().Get("X-Content-Type-Options") != "nosniff") {
			t.Fatal("unexpected preview response")
		}
	}
}
