package httpapi

import "net/http"

// altSvcClear tells browsers to forget any HTTP/3 alternative for this origin. The DO App Platform
// edge advertises `alt-svc: h3` on every app and offers no switch to turn it off; real Safari 26
// then sends large POST bodies (library upload, content image, archive import) over QUIC, where
// they stall at 0 bytes until the edge answers 408. `Alt-Svc: clear` (RFC 7838 §3) makes the
// browser stay on h2. Set before the handler runs, so every response carries it, errors included.
func altSvcClear(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Alt-Svc", "clear")
		next.ServeHTTP(w, r)
	})
}
