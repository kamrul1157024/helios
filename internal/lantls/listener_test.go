package lantls

import (
	"bufio"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// serve starts an HTTP server behind the sniffing listener on loopback and
// returns its address and the pin of its certificate.
func serve(t *testing.T) (string, string) {
	t.Helper()
	store := NewStore(t.TempDir())
	pin, err := store.Ensure("127.0.0.1")
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ln := NewListener(inner, store.TLSConfig())
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "tls=%t", r.TLS != nil)
		}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve: %v", err)
		}
	}()
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return inner.Addr().String(), pin
}

// pinnedConfig trusts the pin and nothing else, the way the clients do.
func pinnedConfig(pin string) *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || SPKIPin(cs.PeerCertificates[0]) != pin {
				return errors.New("pin mismatch")
			}
			return nil
		},
	}
}

func get(t *testing.T, client *http.Client, url string) string {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(body)
}

// The post-quantum claim, proved: a client that offers only the hybrid
// ML-KEM group completes the handshake and negotiates it.
func TestListener_MLKEMOnlyClientConnects(t *testing.T) {
	addr, pin := serve(t)
	cfg := pinnedConfig(pin)
	cfg.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}

	conn, err := tls.Dial("tcp", addr, cfg)
	if err != nil {
		t.Fatalf("ML-KEM-only handshake failed: %v", err)
	}
	defer conn.Close()
	state := conn.ConnectionState()
	if state.CurveID != tls.X25519MLKEM768 {
		t.Errorf("negotiated %v, want X25519MLKEM768", state.CurveID)
	}
	if state.Version != tls.VersionTLS13 {
		t.Errorf("version %x, want TLS 1.3", state.Version)
	}
	if state.NegotiatedProtocol != "" && state.NegotiatedProtocol != "http/1.1" {
		t.Errorf("ALPN %q; WebSocket hijacking needs HTTP/1.1", state.NegotiatedProtocol)
	}
}

func TestListener_DefaultClientPrefersMLKEM(t *testing.T) {
	addr, pin := serve(t)
	conn, err := tls.Dial("tcp", addr, pinnedConfig(pin))
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	defer conn.Close()
	if got := conn.ConnectionState().CurveID; got != tls.X25519MLKEM768 {
		t.Errorf("default Go client negotiated %v, want X25519MLKEM768", got)
	}
}

func TestListener_ServesHTTPSAndLoopbackPlain(t *testing.T) {
	addr, pin := serve(t)

	https := &http.Client{Transport: &http.Transport{TLSClientConfig: pinnedConfig(pin)}}
	if got := get(t, https, "https://"+addr+"/"); got != "tls=true" {
		t.Errorf("HTTPS answered %q", got)
	}
	if got := get(t, http.DefaultClient, "http://"+addr+"/"); got != "tls=false" {
		t.Errorf("loopback plain HTTP answered %q", got)
	}
}

func TestListener_RejectsAnotherKey(t *testing.T) {
	addr, _ := serve(t)
	other, err := NewStore(t.TempDir()).Ensure("")
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if _, err := tls.Dial("tcp", addr, pinnedConfig(other)); err == nil {
		t.Error("a client pinned to another key completed the handshake")
	}
}

func TestListener_TLS12ClientRefused(t *testing.T) {
	addr, pin := serve(t)
	cfg := pinnedConfig(pin)
	cfg.MaxVersion = tls.VersionTLS12
	if _, err := tls.Dial("tcp", addr, cfg); err == nil {
		t.Error("a TLS 1.2 client connected; ML-KEM needs 1.3")
	}
}

func TestRefusePlain_AnswersUpgradeRequired(t *testing.T) {
	server, client := net.Pipe()
	go refusePlain(server)

	if _, err := io.WriteString(client, "GET /api/sessions HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer y\r\n\r\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(client), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUpgradeRequired {
		t.Errorf("status %d, want 426", resp.StatusCode)
	}
	var body struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Error != "https_required" || !strings.Contains(body.Message, "pairing QR") {
		t.Errorf("body = %+v", body)
	}
}

func TestListener_CloseStopsAccept(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ln := NewListener(inner, NewStore(t.TempDir()).TLSConfig())
	if err := ln.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := ln.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("Accept after Close = %v, want net.ErrClosed", err)
	}
}

func TestIsLoopback(t *testing.T) {
	cases := map[string]bool{"127.0.0.1": true, "::1": true, "192.168.1.4": false}
	for ip, want := range cases {
		if got := isLoopback(&net.TCPAddr{IP: net.ParseIP(ip)}); got != want {
			t.Errorf("isLoopback(%s) = %t", ip, got)
		}
	}
}
