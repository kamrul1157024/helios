package server

import "net/http"

// Content-Security-Policy for each HTML page the public server hands out. Both
// pages are reachable without auth, over whatever tunnel the host runs, so the
// browser is told up front what each may load and that no other site may
// frame it.
const (
	// The landing page is static HTML with one inline <style> and no script.
	landingCSP = "default-src 'none'; style-src 'unsafe-inline'; img-src 'self' data:; " +
		"base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
	// The desktop viewer runs guacamole-common-js from its own origin. It draws
	// on canvases from data: and blob: images, plays audio through Web Audio,
	// and talks to the daemon over the same origin's WebSocket.
	desktopCSP = "default-src 'self'; img-src 'self' data: blob:; media-src 'self' data: blob:; " +
		"connect-src 'self' ws: wss:; worker-src 'self' blob:; object-src 'none'; " +
		"base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
)

// setPageHeaders marks a response as an HTML page that must not be sniffed,
// framed or leak its URL in a Referer.
func setPageHeaders(h http.Header, csp string) {
	h.Set("Content-Security-Policy", csp)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
}
