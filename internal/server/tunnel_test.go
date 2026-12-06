package server

import (
	neturl "net/url"
	"testing"
)

func TestRestartRequiredForBind(t *testing.T) {
	tests := []struct {
		provider string
		bind     string
		want     bool
	}{
		{"local", "127.0.0.1", true},
		{"local", "localhost", true},
		{"local", "::1", true},
		{"local", "0.0.0.0", false},
		{"tailscale", "127.0.0.1", false},
		{"cloudflare", "127.0.0.1", false},
		{"custom", "localhost", false},
	}

	for _, tt := range tests {
		if got := restartRequiredForBind(tt.provider, tt.bind); got != tt.want {
			t.Errorf("restartRequiredForBind(%q, %q) = %v, want %v", tt.provider, tt.bind, got, tt.want)
		}
	}
}

func TestPairingLink(t *testing.T) {
	tests := []struct {
		name, url, token, pin, want string
	}{
		{
			name: "no pin keeps the old shape",
			url:  "https://abc.trycloudflare.com", token: "tok",
			want: "helios://pair?url=https://abc.trycloudflare.com&token=tok",
		},
		{
			name: "pin is query-escaped",
			url:  "https://192.168.1.20:7655", token: "tok", pin: "sha256/a+b/c=",
			want: "helios://pair?url=https://192.168.1.20:7655&token=tok&pin=sha256%2Fa%2Bb%2Fc%3D",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := pairingLink(tt.url, tt.token, tt.pin)
			if got != tt.want {
				t.Fatalf("pairingLink = %s, want %s", got, tt.want)
			}
			parsed, err := neturl.Parse(got)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			q := parsed.Query()
			if q.Get("url") != tt.url || q.Get("token") != tt.token || q.Get("pin") != tt.pin {
				t.Errorf("round trip = url %q token %q pin %q", q.Get("url"), q.Get("token"), q.Get("pin"))
			}
		})
	}
}
