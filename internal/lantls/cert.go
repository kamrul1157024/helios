// Package lantls gives the "local" tunnel provider a certificate of its own, so
// the LAN URL is HTTPS without a CA (spec 68).
//
// Clients do not trust the certificate through a chain. They trust the hash of
// its public key, which the pairing QR carries. That is why the key is made
// once and kept: a certificate made again for a new IP address keeps the pin,
// and every paired client keeps working.
package lantls

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	keyFile  = "key.pem"
	certFile = "cert.pem"

	validity = 10 * 365 * 24 * time.Hour
	// renewBefore is how close to expiry a certificate is made again. The key
	// stays, so the margin costs nothing but a write.
	renewBefore = 30 * 24 * time.Hour
)

// Store owns the LAN key and certificate under one directory.
type Store struct {
	dir string

	mu   sync.RWMutex
	key  *ecdsa.PrivateKey
	cert *tls.Certificate
	pin  string
}

// NewStore returns a store for dir. It touches nothing on disk until Ensure.
func NewStore(dir string) *Store {
	return &Store{dir: dir}
}

// Ensure loads the key and certificate, or makes them, so that the certificate
// is valid and names ip. It returns the pin clients must trust. An empty ip
// asks only for a valid certificate.
func (s *Store) Ensure(ip string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return "", fmt.Errorf("create tls dir: %w", err)
	}
	if err := os.Chmod(s.dir, 0o700); err != nil {
		return "", fmt.Errorf("restrict tls dir: %w", err)
	}

	if s.key == nil {
		key, err := loadOrCreateKey(filepath.Join(s.dir, keyFile))
		if err != nil {
			return "", err
		}
		s.key = key
	}

	if s.cert == nil {
		cert, err := loadCert(filepath.Join(s.dir, certFile))
		if err != nil {
			return "", err
		}
		if cert != nil {
			cert.PrivateKey = s.key
		}
		s.cert = cert
	}

	if !usable(s.cert, s.key, ip, time.Now()) {
		cert, err := issue(s.key, ip, time.Now())
		if err != nil {
			return "", err
		}
		block := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
		if err := writePrivate(filepath.Join(s.dir, certFile), block); err != nil {
			return "", err
		}
		s.cert = cert
	}

	s.pin = SPKIPin(s.cert.Leaf)
	return s.pin, nil
}

// Pin is the pin of the current certificate, or "" before Ensure.
func (s *Store) Pin() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.pin
}

// GetCertificate serves the current certificate, so one made again at run
// time is used from the next handshake on.
func (s *Store) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.cert == nil {
		return nil, errors.New("lantls: no certificate loaded")
	}
	return s.cert, nil
}

// TLSConfig is the server configuration for the LAN listener.
//
// CurvePreferences is left unset on purpose: Go's default offers the hybrid
// X25519MLKEM768 first, which is what makes the LAN key exchange post-quantum.
// TLS 1.3 is the floor because ML-KEM exists only there. HTTP/1.1 only,
// because the terminal and desktop sockets hijack the connection.
func (s *Store) TLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS13,
		NextProtos:     []string{"http/1.1"},
		GetCertificate: s.GetCertificate,
	}
}

// SPKIPin is the SHA-256 of a certificate's SubjectPublicKeyInfo, written the
// way HPKP and OkHttp write it.
func SPKIPin(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return "sha256/" + base64.StdEncoding.EncodeToString(sum[:])
}

// loadOrCreateKey reads the key, or makes one if there is none or it does not
// parse. A key that cannot be read for another reason is an error: replacing
// it would change the pin under every paired client.
func loadOrCreateKey(path string) (*ecdsa.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read tls key: %w", err)
	}
	if err == nil {
		if key, perr := parseKey(data); perr == nil {
			if cerr := os.Chmod(path, 0o600); cerr != nil {
				return nil, fmt.Errorf("restrict tls key: %w", cerr)
			}
			return key, nil
		}
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate tls key: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("encode tls key: %w", err)
	}
	if err := writePrivate(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})); err != nil {
		return nil, err
	}
	return key, nil
}

func parseKey(data []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("no PEM block")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse key: %w", err)
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, errors.New("key is not ECDSA P-256")
	}
	return key, nil
}

// loadCert reads the certificate. Missing or unparsable is not an error; it
// only means a new one is due.
func loadCert(path string) (*tls.Certificate, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read tls cert: %w", err)
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, nil
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil //nolint:nilerr // an unparsable cert is replaced, not reported
	}
	return &tls.Certificate{Certificate: [][]byte{block.Bytes}, Leaf: leaf}, nil
}

// usable reports whether cert can be served as it is: it belongs to key, it is
// not close to expiry, and it names ip.
func usable(cert *tls.Certificate, key *ecdsa.PrivateKey, ip string, now time.Time) bool {
	if cert == nil || cert.Leaf == nil {
		return false
	}
	pub, ok := cert.Leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(&key.PublicKey) {
		return false
	}
	if now.Add(renewBefore).After(cert.Leaf.NotAfter) {
		return false
	}
	if ip == "" {
		return true
	}
	return cert.Leaf.VerifyHostname(ip) == nil
}

// issue makes a self-signed certificate for key that names this machine.
func issue(key *ecdsa.PrivateKey, ip string, now time.Time) (*tls.Certificate, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("tls serial: %w", err)
	}
	dns, ips := subjectNames(ip)
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "helios"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(validity),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dns,
		IPAddresses:           ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("create tls cert: %w", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("parse new tls cert: %w", err)
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, nil
}

// subjectNames lists the names a browser or a non-pinning client could use to
// reach this machine. The pinning clients do not read them.
func subjectNames(ip string) ([]string, []net.IP) {
	dns := []string{"localhost"}
	if name, err := os.Hostname(); err == nil && name != "" {
		dns = append(dns, name, name+".local")
	}

	ips := []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok || ipNet.IP.IsLoopback() || ipNet.IP.IsLinkLocalUnicast() {
				continue
			}
			ips = append(ips, ipNet.IP)
		}
	}
	if parsed := net.ParseIP(ip); parsed != nil && !containsIP(ips, parsed) {
		ips = append(ips, parsed)
	}
	return dns, ips
}

func containsIP(ips []net.IP, ip net.IP) bool {
	for _, have := range ips {
		if have.Equal(ip) {
			return true
		}
	}
	return false
}

// writePrivate writes data readable by the owner only, through a rename so a
// crash cannot leave half a key behind.
func writePrivate(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return fmt.Errorf("create %s: %w", filepath.Base(path), err)
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("chmod %s: %w", filepath.Base(path), err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", filepath.Base(path), err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("install %s: %w", filepath.Base(path), err)
	}
	return nil
}
