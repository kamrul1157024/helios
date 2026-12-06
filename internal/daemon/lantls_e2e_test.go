package daemon

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kamrul1157024/helios/internal/lantls"
)

// lanDaemon is a real daemon in "local" mode, with its own HOME and ports, so
// nothing here can touch the daemon the developer is running.
type lanDaemon struct {
	home     string
	internal int
	public   int
}

func buildDaemonBinary(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate the repository")
	}
	root := filepath.Join(filepath.Dir(file), "..", "..")
	bin := filepath.Join(t.TempDir(), "helios")
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/helios")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build helios: %v\n%s", err, out)
	}
	return bin
}

// isolatedEnv is the test's environment with HOME replaced and every HELIOS_
// variable dropped: the test itself may be running inside a Helios session.
func isolatedEnv(home string) []string {
	env := []string{"HOME=" + home}
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "HOME=") || strings.HasPrefix(kv, "HELIOS_") {
			continue
		}
		env = append(env, kv)
	}
	return env
}

func startLANDaemon(t *testing.T) *lanDaemon {
	t.Helper()
	d := &lanDaemon{home: t.TempDir(), internal: freePort(t), public: freePort(t)}
	dir := filepath.Join(d.home, ".helios")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	config := fmt.Sprintf("server:\n  bind: localhost\n  internal_port: %d\n  public_port: %d\ntunnel:\n  provider: local\n", d.internal, d.public)
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(config), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cmd := exec.Command(buildDaemonBinary(t), "daemon", "start")
	cmd.Env = isolatedEnv(d.home)
	logFile, err := os.Create(filepath.Join(d.home, "daemon.out"))
	if err != nil {
		t.Fatalf("create log: %v", err)
	}
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		t.Fatalf("start daemon: %v", err)
	}
	t.Cleanup(func() {
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Logf("signal daemon: %v", err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			if err := cmd.Process.Kill(); err != nil {
				t.Logf("kill daemon: %v", err)
			}
		}
		if err := logFile.Close(); err != nil {
			t.Logf("close log: %v", err)
		}
		if t.Failed() {
			if out, err := os.ReadFile(logFile.Name()); err == nil {
				t.Logf("daemon output:\n%s", out)
			}
		}
	})
	return d
}

func (d *lanDaemon) internalURL(path string) string {
	return fmt.Sprintf("http://127.0.0.1:%d%s", d.internal, path)
}

// tunnelStatus waits for the local provider to publish its URL.
func (d *lanDaemon) tunnelStatus(t *testing.T) (string, string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		var status struct {
			PublicURL string `json:"public_url"`
			TLSPin    string `json:"tls_pin"`
		}
		resp, err := http.Get(d.internalURL("/internal/tunnel/status"))
		if err == nil {
			decodeErr := json.NewDecoder(resp.Body).Decode(&status)
			resp.Body.Close()
			if decodeErr == nil && status.PublicURL != "" {
				return status.PublicURL, status.TLSPin
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("the local tunnel never published a URL")
	return "", ""
}

func pinnedClient(pin string, curves ...tls.CurveID) *http.Client {
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true,
			CurvePreferences:   curves,
			VerifyConnection: func(cs tls.ConnectionState) error {
				if len(cs.PeerCertificates) == 0 || lantls.SPKIPin(cs.PeerCertificates[0]) != pin {
					return errors.New("pin mismatch")
				}
				return nil
			},
		}},
	}
}

func statusOf(t *testing.T, client *http.Client, target string) int {
	t.Helper()
	resp, err := client.Get(target)
	if err != nil {
		t.Fatalf("GET %s: %v", target, err)
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("read %s: %v", target, err)
	}
	return resp.StatusCode
}

func TestE2E_LocalModeServesPinnedHTTPS(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a real daemon")
	}
	if _, err := getLANIPForTest(); err != nil {
		t.Skipf("no LAN address on this machine: %v", err)
	}
	d := startLANDaemon(t)

	publicURL, pin := d.tunnelStatus(t)
	if !strings.HasPrefix(publicURL, "https://") {
		t.Fatalf("local provider published %s, want https", publicURL)
	}
	if !strings.HasPrefix(pin, "sha256/") {
		t.Fatalf("tunnel status pin = %q", pin)
	}
	checkStoredCert(t, d.home, pin, publicURL)
	checkPairingLink(t, d, publicURL, pin)

	health := publicURL + "/api/health"
	if got := statusOf(t, pinnedClient(pin, tls.X25519MLKEM768), health); got != http.StatusOK {
		t.Errorf("ML-KEM-only pinned client got %d from %s", got, health)
	}

	other, err := lantls.NewStore(t.TempDir()).Ensure("")
	if err != nil {
		t.Fatalf("other key: %v", err)
	}
	if _, err := pinnedClient(other).Get(health); err == nil {
		t.Error("a client pinned to another key reached the daemon")
	}

	// Loopback keeps plain HTTP for the desktop app and the other tunnels.
	loopback := fmt.Sprintf("http://127.0.0.1:%d/api/health", d.public)
	if got := statusOf(t, http.DefaultClient, loopback); got != http.StatusOK {
		t.Errorf("plain HTTP on loopback got %d", got)
	}
	// The LAN address is not loopback, even from this machine: plain HTTP
	// there is what an old client sends, and it is refused.
	plainLAN := "http://" + strings.TrimPrefix(publicURL, "https://") + "/api/health"
	if got := statusOf(t, http.DefaultClient, plainLAN); got != http.StatusUpgradeRequired {
		t.Errorf("plain HTTP on the LAN address got %d, want 426", got)
	}
}

func checkStoredCert(t *testing.T, home, pin, publicURL string) {
	t.Helper()
	dir := filepath.Join(home, ".helios", "tls")
	info, err := os.Stat(filepath.Join(dir, "key.pem"))
	if err != nil {
		t.Fatalf("stat key: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("key.pem mode = %o, want 600", info.Mode().Perm())
	}
	data, err := os.ReadFile(filepath.Join(dir, "cert.pem"))
	if err != nil {
		t.Fatalf("read cert: %v", err)
	}
	block, _ := pem.Decode(data)
	if block == nil {
		t.Fatal("cert.pem has no PEM block")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse cert: %v", err)
	}
	if lantls.SPKIPin(cert) != pin {
		t.Error("the stored certificate does not carry the advertised pin")
	}
	u, err := url.Parse(publicURL)
	if err != nil {
		t.Fatalf("parse URL: %v", err)
	}
	if err := cert.VerifyHostname(u.Hostname()); err != nil {
		t.Errorf("certificate does not name the published address: %v", err)
	}
}

func checkPairingLink(t *testing.T, d *lanDaemon, publicURL, pin string) {
	t.Helper()
	resp, err := http.Post(d.internalURL("/internal/device/create"), "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("device create: %v", err)
	}
	defer resp.Body.Close()
	var created struct {
		SetupURL string `json:"setup_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatalf("decode device create: %v", err)
	}
	link, err := url.Parse(created.SetupURL)
	if err != nil {
		t.Fatalf("parse setup_url %q: %v", created.SetupURL, err)
	}
	q := link.Query()
	if q.Get("url") != publicURL || q.Get("pin") != pin || q.Get("token") == "" {
		t.Errorf("setup_url %s does not carry url, token and pin", created.SetupURL)
	}
}

// getLANIPForTest mirrors what the local provider looks for, so the test
// skips on a machine where the provider could not publish anything.
func getLANIPForTest() (net.IP, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, fmt.Errorf("interface addrs: %w", err)
	}
	for _, addr := range addrs {
		if ipNet, ok := addr.(*net.IPNet); ok && !ipNet.IP.IsLoopback() && ipNet.IP.To4() != nil {
			return ipNet.IP, nil
		}
	}
	return nil, errors.New("no IPv4 LAN address")
}
