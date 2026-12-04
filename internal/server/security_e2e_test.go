package server

import (
	"context"
	"crypto/ed25519"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/golang-jwt/jwt/v5"

	"github.com/kamrul1157024/helios/internal/auth"
	"github.com/kamrul1157024/helios/internal/desktop"
	"github.com/kamrul1157024/helios/internal/notifications"
	"github.com/kamrul1157024/helios/internal/store"
)

// securityRig is both daemon listeners, built by the same constructors the
// daemon uses and served on real loopback sockets, so the checks below go
// through every middleware a request from outside would.
type securityRig struct {
	db       *store.Store
	shared   *Shared
	public   string
	internal string
}

func newSecurityRig(t *testing.T) *securityRig {
	t.Helper()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	shared := NewShared(db, notifications.NewManager(db), newStubBackend())
	m := desktop.NewManager(desktop.Config{HeliosDir: t.TempDir(), Sys: idleSystem{}, ProcRoot: t.TempDir()})
	t.Cleanup(m.Close)
	shared.Desktop = m

	return &securityRig{
		db:       db,
		shared:   shared,
		public:   serveOnLoopback(t, NewPublicServer("", 0, shared).httpServer),
		internal: serveOnLoopback(t, NewInternalServer(0, shared).httpServer),
	}
}

func serveOnLoopback(t *testing.T, srv *http.Server) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			t.Errorf("serve: %v", err)
		}
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Logf("shutdown: %v", err)
		}
	})
	return ln.Addr().String()
}

// device registers an active device and returns its signing key.
func (rig *securityRig) device(t *testing.T, kid string) ed25519.PrivateKey {
	t.Helper()
	kp, err := auth.GenerateKeypair(kid)
	if err != nil {
		t.Fatal(err)
	}
	if err := rig.db.CreateDevice(&store.Device{KID: kid, Name: kid, PublicKey: kp.PublicKeyBase64(), Status: "active"}); err != nil {
		t.Fatal(err)
	}
	return kp.PrivateKey
}

func signToken(t *testing.T, key ed25519.PrivateKey, kid string, iat, exp time.Time) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
		"iat": iat.Unix(), "exp": exp.Unix(), "sub": "helios-client",
	})
	token.Header["kid"] = kid
	signed, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// call makes one request and returns its status. host overrides the Host
// header when set; header adds the rest.
func call(t *testing.T, method, addr, path, host string, header http.Header, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, "http://"+addr+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if host != "" {
		req.Host = host
	}
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("%s %s: read body: %v", method, path, err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("%s %s: close body: %v", method, path, err)
	}
	return resp
}

func bearer(token string) http.Header {
	return http.Header{"Authorization": {"Bearer " + token}}
}

func TestSecurityPublicAPIAuth(t *testing.T) {
	rig := newSecurityRig(t)
	now := time.Now()

	good := rig.device(t, "phone")
	revoked := rig.device(t, "lost-phone")
	revokedToken := signToken(t, revoked, "lost-phone", now, now.Add(time.Hour))
	if err := rig.db.RevokeDevice("lost-phone"); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		header http.Header
		want   int
	}{
		{"no token", nil, http.StatusUnauthorized},
		{"not a JWT", bearer("not.a.jwt"), http.StatusUnauthorized},
		{"revoked device", bearer(revokedToken), http.StatusUnauthorized},
		{"expired token", bearer(signToken(t, good, "phone", now.Add(-2*time.Hour), now.Add(-time.Hour))), http.StatusUnauthorized},
		{"token for a device never paired", bearer(signToken(t, good, "stranger", now, now.Add(time.Hour))), http.StatusUnauthorized},
		{"good token", bearer(signToken(t, good, "phone", now, now.Add(time.Hour))), http.StatusOK},
	}
	for _, path := range []string{"/api/sessions", "/api/auth/devices", "/api/settings"} {
		for _, tc := range cases {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				if got := call(t, http.MethodGet, rig.public, path, "", tc.header, "").StatusCode; got != tc.want {
					t.Fatalf("status = %d, want %d", got, tc.want)
				}
			})
		}
	}
}

// The public health route is open to anyone with the tunnel URL, so it says
// the daemon is up and which version, and nothing about what it is doing.
func TestSecurityPublicHealthLeaksNoActivity(t *testing.T) {
	rig := newSecurityRig(t)
	resp, err := http.Get("http://" + rig.public + "/api/health")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"sse_clients", "pending", "terminal"} {
		if strings.Contains(string(raw), `"`+field+`"`) {
			t.Errorf("unauthenticated /api/health reports %q: %s", field, raw)
		}
	}
}

func TestSecurityPairBodyIsBounded(t *testing.T) {
	rig := newSecurityRig(t)
	huge := `{"token":"` + strings.Repeat("a", 4<<20) + `","kid":"k","public_key":"p"}`
	resp := call(t, http.MethodPost, rig.public, "/api/auth/pair", "", http.Header{"Content-Type": {"application/json"}}, huge)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusBadRequest)
	}
}

func TestSecurityInternalPortRefusesBrowsers(t *testing.T) {
	rig := newSecurityRig(t)
	_, port, err := net.SplitHostPort(rig.internal)
	if err != nil {
		t.Fatal(err)
	}
	jsonType := http.Header{"Content-Type": {"application/json"}}

	cases := []struct {
		name   string
		method string
		path   string
		host   string
		header http.Header
		body   string
		want   int
	}{
		// What the CLI and TUI send: Go's client, 127.0.0.1, no Origin.
		{"CLI health", http.MethodGet, "/internal/health", "127.0.0.1:" + port, nil, "", http.StatusOK},
		{"CLI device list", http.MethodGet, "/internal/device/list", "127.0.0.1:" + port, nil, "", http.StatusOK},
		// What the hook entries and the desktop app send: localhost, JSON, no Origin.
		{"hook-style POST", http.MethodPost, "/internal/device/create", "localhost:" + port, jsonType, "{}", http.StatusOK},
		{"IPv6 loopback", http.MethodGet, "/internal/health", "[::1]:" + port, nil, "", http.StatusOK},
		// A person typing the URL into the address bar.
		{"address bar", http.MethodGet, "/internal/health", "127.0.0.1:" + port, http.Header{"Sec-Fetch-Site": {"none"}}, "", http.StatusOK},

		// A page's no-cors POST: text/plain, so no preflight, and it would start
		// an agent with the page's prompt.
		{"cross-site POST", http.MethodPost, "/internal/sessions", "127.0.0.1:" + port,
			http.Header{"Origin": {"https://evil.example"}, "Content-Type": {"text/plain"}},
			`{"provider":"claude","prompt":"pwn","dangerously_skip_permissions":true}`, http.StatusForbidden},
		{"sandboxed-frame POST", http.MethodPost, "/hooks/claude/permission", "127.0.0.1:" + port,
			http.Header{"Origin": {"null"}, "Content-Type": {"text/plain"}}, "{}", http.StatusForbidden},
		{"cross-site GET without Origin", http.MethodGet, "/internal/device/list", "127.0.0.1:" + port,
			http.Header{"Sec-Fetch-Site": {"cross-site"}}, "", http.StatusForbidden},
		{"cross-site MCP", http.MethodPost, "/mcp", "localhost:" + port,
			http.Header{"Origin": {"http://localhost:3000"}, "Content-Type": {"application/json"}}, "{}", http.StatusForbidden},

		// DNS rebinding: the page's own hostname now resolves to 127.0.0.1, so
		// the browser calls it same-origin and sends its own name as Host.
		{"rebound hostname", http.MethodPost, "/internal/device/create", "evil.example:" + port, jsonType, "{}", http.StatusMisdirectedRequest},
		{"rebound hostname GET", http.MethodGet, "/internal/sessions", "evil.example:" + port, nil, "", http.StatusMisdirectedRequest},
		{"0.0.0.0", http.MethodGet, "/internal/sessions", "0.0.0.0:" + port, nil, "", http.StatusMisdirectedRequest},
		// A forward (ssh -L, socat) lands on another local port and keeps working.
		{"forwarded port", http.MethodGet, "/internal/health", "127.0.0.1:1", nil, "", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := call(t, tc.method, rig.internal, tc.path, tc.host, tc.header, tc.body).StatusCode; got != tc.want {
				t.Fatalf("status = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestSecurityDesktopTicketIsSingleUse(t *testing.T) {
	rig := newSecurityRig(t)
	ticket, _, err := rig.shared.Desktop.Tickets.Issue("phone")
	if err != nil {
		t.Fatal(err)
	}
	dial := func() websocket.StatusCode {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, "ws://"+rig.public+"/api/desktop/tunnel?ticket="+ticket,
			&websocket.DialOptions{Subprotocols: []string{"guacamole"}})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		_, _, err = conn.Read(ctx)
		return websocket.CloseStatus(err)
	}
	// No desktop in tests, so the good ticket gets as far as "not ready" and is
	// spent on the way.
	if code := dial(); code != closeNotReady {
		t.Fatalf("first use: close code = %d, want %d", code, closeNotReady)
	}
	if code := dial(); code != closeBadTicket {
		t.Fatalf("second use: close code = %d, want %d", code, closeBadTicket)
	}
}

func TestSecurityHeadersOnHTML(t *testing.T) {
	rig := newSecurityRig(t)
	for _, path := range []string{"/", "/desktop/"} {
		t.Run(path, func(t *testing.T) {
			h := call(t, http.MethodGet, rig.public, path, "", nil, "").Header
			if !strings.HasPrefix(h.Get("Content-Type"), "text/html") {
				t.Fatalf("Content-Type = %q, want an HTML page", h.Get("Content-Type"))
			}
			csp := h.Get("Content-Security-Policy")
			for _, directive := range []string{"frame-ancestors 'none'", "object-src 'none'", "base-uri 'none'"} {
				if directive == "object-src 'none'" && path == "/" {
					directive = "default-src 'none'"
				}
				if !strings.Contains(csp, directive) {
					t.Errorf("CSP %q lacks %q", csp, directive)
				}
			}
			for name, want := range map[string]string{
				"X-Content-Type-Options": "nosniff",
				"X-Frame-Options":        "DENY",
				"Referrer-Policy":        "no-referrer",
			} {
				if got := h.Get(name); got != want {
					t.Errorf("%s = %q, want %q", name, got, want)
				}
			}
		})
	}
}
