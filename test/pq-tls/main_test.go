package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"testing"
)

// The CLI and TUI reach a daemon through net/http with Go's default TLS
// settings. Go 1.24 put X25519MLKEM768 first in those defaults; this pins it,
// and pins the fallback to X25519 for a server that has no ML-KEM.
func TestDefaultClientKeyExchange(t *testing.T) {
	for _, group := range []tls.CurveID{tls.X25519MLKEM768, tls.X25519} {
		t.Run(group.String(), func(t *testing.T) {
			srv, err := start(group)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := srv.close(); err != nil {
					t.Error(err)
				}
			})

			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(srv.CertPEM) {
				t.Fatal("append certificate")
			}
			// Clone the default transport and change only the trust, so every
			// other TLS setting is the one a real client gets.
			transport := http.DefaultTransport.(*http.Transport).Clone()
			transport.TLSClientConfig = &tls.Config{RootCAs: pool}
			client := &http.Client{Transport: transport}

			res, err := client.Get(srv.URL + "/")
			if err != nil {
				t.Fatalf("GET against a server that accepts only %v: %v", group, err)
			}
			defer res.Body.Close()
			var body struct{ Curve string }
			if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if res.TLS.CurveID != group {
				t.Errorf("client saw curve %v, want %v", res.TLS.CurveID, group)
			}
			if body.Curve != group.String() {
				t.Errorf("server saw curve %q, want %v", body.Curve, group)
			}
		})
	}
}
