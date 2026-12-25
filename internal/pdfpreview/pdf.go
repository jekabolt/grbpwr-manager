// Package pdfpreview serves bytes for the canvas reader after a share handler
// has checked the link and selected the stored object.
package pdfpreview

import (
	"bufio"
	"io"
	"net/http"
	"strconv"
)

// Write closes the stream. Return false only before committing any response.
func Write(w http.ResponseWriter, src io.ReadCloser, size int64) bool {
	defer src.Close()
	if size < 5 || size > 100<<20 {
		return false
	}
	in := bufio.NewReader(src)
	prefix, err := in.Peek(5)
	if err != nil || string(prefix) != "%PDF-" {
		return false
	}
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", "attachment")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Length", strconv.FormatInt(size, 10))
	h.Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	// A short read fails the advertised Content-Length. Never append an error page.
	_, _ = io.CopyN(w, in, size)
	return true
}
