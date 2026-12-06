// Command pq-tls serves HTTPS that accepts only the post-quantum hybrid key
// exchange X25519MLKEM768, so a client that completes a request against it has
// proven it offers that group.
//
// With -classical it accepts only X25519 instead, which stands in for a server
// that has not adopted ML-KEM: a client must still fall back to reach it.
//
// It prints one JSON line to stdout, {"url": ..., "ca": ...}, with the PEM of
// its self-signed certificate for the client to trust, then serves until
// killed. GET / answers {"curve": ...} with the group the handshake used, and
// GET /ws upgrades to a WebSocket that sends the same name as one text message.
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/coder/websocket"
)

func main() {
	classical := flag.Bool("classical", false, "accept only X25519 instead of X25519MLKEM768")
	flag.Parse()
	group := tls.X25519MLKEM768
	if *classical {
		group = tls.X25519
	}
	srv, err := start(group)
	if err != nil {
		log.Fatal(err)
	}
	line, err := json.Marshal(map[string]string{"url": srv.URL, "ca": string(srv.CertPEM)})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Fprintln(os.Stdout, string(line))
	select {}
}

// server is a running PQ-only HTTPS listener.
type server struct {
	URL     string
	CertPEM []byte
	close   func() error
}

// start listens on a loopback port and serves until close is called. The
// handshake accepts only group.
func start(group tls.CurveID) (*server, error) {
	cert, certPEM, err := selfSigned()
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen: %w", err)
	}
	cfg := &tls.Config{
		Certificates:     []tls.Certificate{cert},
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{group},
	}
	hs := &http.Server{Handler: handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := hs.Serve(tls.NewListener(ln, cfg)); err != nil && err != http.ErrServerClosed {
			log.Print(err)
		}
	}()
	return &server{
		URL:     "https://" + ln.Addr().String(),
		CertPEM: certPEM,
		close:   func() error { return hs.Shutdown(context.Background()) },
	}, nil
}

func handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]string{"curve": curve(r)}); err != nil {
			log.Print(err)
		}
	})
	mux.HandleFunc("GET /ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			log.Print(err)
			return
		}
		if err := c.Write(r.Context(), websocket.MessageText, []byte(curve(r))); err != nil {
			log.Print(err)
		}
		if err := c.Close(websocket.StatusNormalClosure, ""); err != nil {
			log.Print(err)
		}
	})
	return mux
}

func curve(r *http.Request) string {
	if r.TLS == nil {
		return ""
	}
	return r.TLS.CurveID.String()
}

// selfSigned makes a throwaway certificate for 127.0.0.1 and localhost.
func selfSigned() (tls.Certificate, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("generate key: %w", err)
	}
	// A random serial in the name too: two servers' certificates in one trust
	// store must not share a subject, or a verifier can pick the wrong one.
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 64))
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("generate serial: %w", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: fmt.Sprintf("pq-tls %x", serial)},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:              []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("create certificate: %w", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, certPEM, nil
}
