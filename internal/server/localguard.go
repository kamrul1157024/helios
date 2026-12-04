package server

import (
	"net"
	"net/http"
	"strings"
)

// localOnly guards the internal listener against the one caller its loopback
// bind does not keep out: a web page in a browser on the same machine.
//
// The internal API has no auth, because reaching 127.0.0.1 is meant to be the
// proof of being the user. A browser breaks that assumption twice. Any page can
// fire a "simple" cross-origin POST at http://127.0.0.1:<port> — no preflight,
// text/plain body, the response unreadable but the side effect done — and that
// is enough to start a session with an attacker's prompt. And a page whose own
// hostname rebinds to 127.0.0.1 is same-origin with the daemon, so it can read
// the answers too, pairing tokens included.
//
// Every legitimate caller is a program: the CLI and TUI (Go), the hook entries
// (Claude Code's HTTP hooks and curl from Codex), the MCP client, and the
// desktop app's main process (Node fetch). None of them sends Origin or the
// Sec-Fetch headers, and all of them address the daemon as localhost,
// 127.0.0.1 or [::1]. A browser always names the page's host in Host and sends
// Origin on every POST, so the two checks below refuse it without touching any
// of those.
func localOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHost(r) {
			jsonError(w, "the internal API answers only to localhost", http.StatusMisdirectedRequest)
			return
		}
		if fromBrowser(r) {
			jsonError(w, "the internal API does not accept requests from web pages", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// loopbackHost reports whether the Host header names this machine by a
// loopback name, on the port the request arrived on. A DNS-rebinding page
// cannot pass it: its Host is its own domain, whatever that resolves to.
func loopbackHost(r *http.Request) bool {
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		// No port: only possible on a default port, which this listener is not
		// on, or from a hand-written request. Judge the name alone.
		host, port = r.Host, ""
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if !strings.EqualFold(host, "localhost") {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return false
		}
	}
	if port == "" {
		return true
	}
	local, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		return true
	}
	_, localPort, err := net.SplitHostPort(local.String())
	if err != nil {
		return true
	}
	return port == localPort
}

// fromBrowser reports whether a browser sent the request on a page's behalf.
// Origin is on every cross-origin request and every POST a browser makes;
// Sec-Fetch-Site covers the GETs that omit it (an <img> or <script> tag). "none"
// is the one value a person causes by typing the URL in the address bar.
func fromBrowser(r *http.Request) bool {
	if r.Header.Get("Origin") != "" {
		return true
	}
	site := r.Header.Get("Sec-Fetch-Site")
	return site != "" && site != "none"
}
