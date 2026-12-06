package tunnel

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestCloudflaredArgsAskForPostQuantum(t *testing.T) {
	got := cloudflaredArgs("http://localhost:7655", true)
	want := []string{"tunnel", "--post-quantum", "--url", "http://localhost:7655"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("args = %v, want %v", got, want)
	}
	got = cloudflaredArgs("http://localhost:7655", false)
	want = []string{"tunnel", "--url", "http://localhost:7655"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("classical args = %v, want %v", got, want)
	}
}

// fakeCloudflared puts a cloudflared on PATH that prints a quick-tunnel URL,
// unless it is given --post-quantum and pqFails is set, when it exits at once
// the way cloudflared does when QUIC cannot reach the edge.
func fakeCloudflared(t *testing.T, pqFails bool) {
	t.Helper()
	dir := t.TempDir()
	fail := "false"
	if pqFails {
		fail = "true"
	}
	script := `#!/bin/sh
for a in "$@"; do
  if [ "$a" = "--post-quantum" ] && ` + fail + `; then echo "ERR failed to connect" >&2; exit 1; fi
done
echo "INF |  https://fake-tunnel.trycloudflare.com" >&2
exec sleep 30
`
	if err := os.WriteFile(filepath.Join(dir, "cloudflared"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestCloudflareStartsPostQuantum(t *testing.T) {
	fakeCloudflared(t, false)
	tun := &CloudflareTunnel{}
	if err := tun.Start(7655); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := tun.Stop(); err != nil {
			t.Log(err)
		}
	})
	if !tun.PostQuantum || tun.URL() != "https://fake-tunnel.trycloudflare.com" {
		t.Fatalf("PostQuantum = %v, URL = %q", tun.PostQuantum, tun.URL())
	}
}

func TestCloudflareFallsBackWhenPostQuantumFails(t *testing.T) {
	fakeCloudflared(t, true)
	tun := &CloudflareTunnel{}
	if err := tun.Start(7655); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := tun.Stop(); err != nil {
			t.Log(err)
		}
	})
	if tun.PostQuantum || tun.URL() == "" {
		t.Fatalf("PostQuantum = %v, URL = %q; want a classical tunnel", tun.PostQuantum, tun.URL())
	}
}
