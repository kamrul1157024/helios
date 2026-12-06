package lantls

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func leafOf(t *testing.T, s *Store) *x509.Certificate {
	t.Helper()
	cert, err := s.GetCertificate(nil)
	if err != nil {
		t.Fatalf("GetCertificate: %v", err)
	}
	return cert.Leaf
}

func TestEnsure_MakesKeyAndCertPrivately(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tls")
	s := NewStore(dir)

	pin, err := s.Ensure("192.168.77.5")
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if !strings.HasPrefix(pin, "sha256/") {
		t.Errorf("pin %q lacks the sha256/ prefix", pin)
	}

	for name, want := range map[string]os.FileMode{".": 0o700, keyFile: 0o600, certFile: 0o600} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("stat %s: %v", name, err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s mode = %o, want %o", name, got, want)
		}
	}
}

func TestEnsure_CertificateNamesThisMachine(t *testing.T) {
	s := NewStore(t.TempDir())
	if _, err := s.Ensure("192.168.77.5"); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	leaf := leafOf(t, s)

	for _, name := range []string{"192.168.77.5", "127.0.0.1", "::1", "localhost"} {
		if err := leaf.VerifyHostname(name); err != nil {
			t.Errorf("certificate does not name %s: %v", name, err)
		}
	}
	if host, err := os.Hostname(); err == nil && host != "" {
		if err := leaf.VerifyHostname(host); err != nil {
			t.Errorf("certificate does not name the hostname %s: %v", host, err)
		}
	}
	if leaf.IsCA {
		t.Error("the LAN certificate must not be a CA")
	}
	if time.Until(leaf.NotAfter) < 9*365*24*time.Hour {
		t.Errorf("validity ends %v; want about ten years", leaf.NotAfter)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{}); err == nil {
		t.Error("a self-signed certificate verified against the system roots")
	}
}

func TestSPKIPin_IsHashOfPublicKeyInfo(t *testing.T) {
	s := NewStore(t.TempDir())
	pin, err := s.Ensure("")
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	leaf := leafOf(t, s)
	sum := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	if want := "sha256/" + base64.StdEncoding.EncodeToString(sum[:]); pin != want {
		t.Errorf("pin = %s, want %s", pin, want)
	}
	if s.Pin() != pin {
		t.Errorf("Pin() = %s, want %s", s.Pin(), pin)
	}
}

// The whole design rests on this: a new address means a new certificate, but
// the key and so the pin stay, and a paired client does not notice.
func TestEnsure_NewIPKeepsThePin(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)
	pin, err := s.Ensure("10.0.0.5")
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	before := leafOf(t, s)

	again, err := s.Ensure("10.9.9.9")
	if err != nil {
		t.Fatalf("Ensure new IP: %v", err)
	}
	after := leafOf(t, s)

	if again != pin {
		t.Errorf("pin changed from %s to %s", pin, again)
	}
	if before.SerialNumber.Cmp(after.SerialNumber) == 0 {
		t.Error("the certificate was not made again for the new IP")
	}
	if err := after.VerifyHostname("10.9.9.9"); err != nil {
		t.Errorf("new certificate does not name the new IP: %v", err)
	}
}

func TestEnsure_ReloadsFromDiskWithoutRewriting(t *testing.T) {
	dir := t.TempDir()
	pin, err := NewStore(dir).Ensure("10.0.0.5")
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	certBefore, err := os.ReadFile(filepath.Join(dir, certFile))
	if err != nil {
		t.Fatalf("read cert: %v", err)
	}

	again, err := NewStore(dir).Ensure("10.0.0.5")
	if err != nil {
		t.Fatalf("Ensure after restart: %v", err)
	}
	certAfter, err := os.ReadFile(filepath.Join(dir, certFile))
	if err != nil {
		t.Fatalf("read cert: %v", err)
	}
	if again != pin {
		t.Errorf("pin changed across a restart: %s -> %s", pin, again)
	}
	if string(certBefore) != string(certAfter) {
		t.Error("a valid certificate was rewritten on restart")
	}
}

func TestEnsure_ReplacesBrokenCertKeepsKey(t *testing.T) {
	dir := t.TempDir()
	pin, err := NewStore(dir).Ensure("")
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, certFile), []byte("garbage"), 0o600); err != nil {
		t.Fatalf("corrupt cert: %v", err)
	}
	again, err := NewStore(dir).Ensure("")
	if err != nil {
		t.Fatalf("Ensure over a broken cert: %v", err)
	}
	if again != pin {
		t.Errorf("a broken certificate changed the pin: %s -> %s", pin, again)
	}
}

// A certificate that belongs to some other key must not be served: the pin
// would not match what the handshake proves.
func TestEnsure_ReplacesCertForAnotherKey(t *testing.T) {
	dir := t.TempDir()
	pin, err := NewStore(dir).Ensure("")
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	other := t.TempDir()
	if _, err := NewStore(other).Ensure(""); err != nil {
		t.Fatalf("Ensure other: %v", err)
	}
	foreign, err := os.ReadFile(filepath.Join(other, certFile))
	if err != nil {
		t.Fatalf("read foreign cert: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, certFile), foreign, 0o600); err != nil {
		t.Fatalf("plant foreign cert: %v", err)
	}

	s := NewStore(dir)
	again, err := s.Ensure("")
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if again != pin {
		t.Errorf("pin = %s, want the key's own %s", again, pin)
	}
	if SPKIPin(leafOf(t, s)) != pin {
		t.Error("served certificate does not carry the store's key")
	}
}

func TestEnsure_LostKeyChangesThePin(t *testing.T) {
	dir := t.TempDir()
	pin, err := NewStore(dir).Ensure("")
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, keyFile)); err != nil {
		t.Fatalf("remove key: %v", err)
	}
	again, err := NewStore(dir).Ensure("")
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if again == pin {
		t.Error("a new key kept the old pin")
	}
}

func TestEnsure_TightensLooseKeyMode(t *testing.T) {
	dir := t.TempDir()
	if _, err := NewStore(dir).Ensure(""); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	key := filepath.Join(dir, keyFile)
	if err := os.Chmod(key, 0o644); err != nil {
		t.Fatalf("loosen: %v", err)
	}
	if _, err := NewStore(dir).Ensure(""); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	info, err := os.Stat(key)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("key mode = %o, want 600", info.Mode().Perm())
	}
}

func TestUsable_RenewsNearExpiry(t *testing.T) {
	s := NewStore(t.TempDir())
	if _, err := s.Ensure(""); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	cert, err := s.GetCertificate(nil)
	if err != nil {
		t.Fatalf("GetCertificate: %v", err)
	}
	if !usable(cert, s.key, "", time.Now()) {
		t.Fatal("a fresh certificate is not usable")
	}
	if usable(cert, s.key, "", cert.Leaf.NotAfter.Add(-renewBefore/2)) {
		t.Error("a certificate inside the renewal margin is still usable")
	}
}

func TestKeyFileIsPKCS8P256(t *testing.T) {
	dir := t.TempDir()
	if _, err := NewStore(dir).Ensure(""); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, keyFile))
	if err != nil {
		t.Fatalf("read key: %v", err)
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" {
		t.Fatalf("key file is not a PKCS#8 PEM block")
	}
	if _, err := parseKey(data); err != nil {
		t.Errorf("parseKey: %v", err)
	}
}

func TestTLSConfig_KeepsPostQuantumDefaults(t *testing.T) {
	cfg := NewStore(t.TempDir()).TLSConfig()
	if cfg.CurvePreferences != nil {
		t.Errorf("CurvePreferences = %v; leave it nil so Go offers X25519MLKEM768", cfg.CurvePreferences)
	}
	if cfg.MinVersion != tls.VersionTLS13 {
		t.Errorf("MinVersion = %x, want TLS 1.3", cfg.MinVersion)
	}
	if len(cfg.NextProtos) != 1 || cfg.NextProtos[0] != "http/1.1" {
		t.Errorf("NextProtos = %v, want [http/1.1]", cfg.NextProtos)
	}
}

func TestSubjectNames_IncludesRequestedIP(t *testing.T) {
	_, ips := subjectNames("203.0.113.7")
	if !containsIP(ips, net.ParseIP("203.0.113.7")) {
		t.Errorf("SANs %v do not include the requested IP", ips)
	}
}
