package tunnel

import (
	"errors"
	"testing"
)

type fakeCerts struct {
	pin   string
	err   error
	asked []string
}

func (f *fakeCerts) Ensure(ip string) (string, error) {
	f.asked = append(f.asked, ip)
	return f.pin, f.err
}

func TestLocalTunnelPublish_WithCertsIsHTTPSAndPinned(t *testing.T) {
	certs := &fakeCerts{pin: "sha256/abc="}
	lt := &LocalTunnel{port: 7655, certs: certs}

	if err := lt.publish("192.168.1.20"); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if lt.URL() != "https://192.168.1.20:7655" {
		t.Errorf("URL = %s", lt.URL())
	}
	if lt.Pin() != "sha256/abc=" {
		t.Errorf("Pin = %s", lt.Pin())
	}
	if len(certs.asked) != 1 || certs.asked[0] != "192.168.1.20" {
		t.Errorf("certificate was asked to cover %v, want the LAN IP", certs.asked)
	}
}

func TestLocalTunnelPublish_WithoutCertsStaysPlain(t *testing.T) {
	lt := &LocalTunnel{port: 7655}
	if err := lt.publish("192.168.1.20"); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if lt.URL() != "http://192.168.1.20:7655" || lt.Pin() != "" {
		t.Errorf("URL = %s, pin = %q", lt.URL(), lt.Pin())
	}
}

// A certificate that cannot be made must not fall back to a plain URL: the
// listener speaks TLS, so the URL would point at nothing.
func TestLocalTunnelPublish_CertFailureIsAnError(t *testing.T) {
	lt := &LocalTunnel{port: 7655, certs: &fakeCerts{err: errors.New("disk full")}}
	if err := lt.publish("192.168.1.20"); err == nil {
		t.Fatal("publish succeeded without a certificate")
	}
}

func TestManagerStatus_ReportsPin(t *testing.T) {
	m := NewManager(t.TempDir())
	m.SetLocalCerts(&fakeCerts{pin: "sha256/abc="})
	tun, err := m.newTunnel("local", "", 7655)
	if err != nil {
		t.Fatalf("newTunnel: %v", err)
	}
	lt, ok := tun.(*LocalTunnel)
	if !ok {
		t.Fatalf("newTunnel(local) = %T", tun)
	}
	if err := lt.publish("10.0.0.2"); err != nil {
		t.Fatalf("publish: %v", err)
	}
	m.active = lt

	status := m.Status()
	if status["tls_pin"] != "sha256/abc=" {
		t.Errorf("status tls_pin = %v", status["tls_pin"])
	}
	if status["public_url"] != "https://10.0.0.2:7655" {
		t.Errorf("status public_url = %v", status["public_url"])
	}
}

func TestManagerStatus_NoPinForPlainProviders(t *testing.T) {
	m := NewManager(t.TempDir())
	m.active = &CustomTunnel{customURL: "https://example.com"}
	if _, ok := m.Status()["tls_pin"]; ok {
		t.Error("a provider without a pin reported one")
	}
}
