package server

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kamrul1157024/helios/internal/auth"
	"github.com/kamrul1157024/helios/internal/store"
)

type rateBucket struct {
	count       int
	windowStart time.Time
}

type ipRateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*rateBucket
	rate    int
	window  time.Duration
}

func newIPRateLimiter(rate int, window time.Duration) *ipRateLimiter {
	l := &ipRateLimiter{
		buckets: make(map[string]*rateBucket),
		rate:    rate,
		window:  window,
	}
	go l.cleanup()
	return l
}

func (l *ipRateLimiter) allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	b, ok := l.buckets[ip]
	if !ok || now.Sub(b.windowStart) >= l.window {
		l.buckets[ip] = &rateBucket{count: 1, windowStart: now}
		return true
	}
	if b.count >= l.rate {
		return false
	}
	b.count++
	return true
}

func (l *ipRateLimiter) cleanup() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for range ticker.C {
		l.mu.Lock()
		now := time.Now()
		for ip, b := range l.buckets {
			if now.Sub(b.windowStart) >= l.window {
				delete(l.buckets, ip)
			}
		}
		l.mu.Unlock()
	}
}

// clientIP identifies the peer for rate-limiting purposes.
//
// Every tunnel provider proxies from loopback, so RemoteAddr alone is
// 127.0.0.1 for all remote callers and collapses a per-IP limit into a single
// global bucket. X-Forwarded-For carries the real client, so it is honoured
// when the immediate peer is loopback — a local tunnel agent — and never from
// a direct remote peer.
//
// Only the right-most entry counts. Each proxy appends the address it saw, so
// the last entry is the one the tunnel wrote, and everything to its left came
// from the client, who can put anything there. Reading the left-most entry let
// a caller pick a fresh bucket for every request.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}

	peer := net.ParseIP(host)
	if peer == nil || !peer.IsLoopback() {
		return host
	}
	if ip := lastForwarded(r.Header.Values("X-Forwarded-For")); ip != "" {
		return ip
	}
	return host
}

// lastForwarded returns the right-most address across every X-Forwarded-For
// line, or "" when that entry is missing or is not an IP. A repeated header is
// one list in order, so its last line holds the entry the nearest proxy added.
func lastForwarded(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	parts := strings.Split(lines[len(lines)-1], ",")
	if ip := net.ParseIP(strings.TrimSpace(parts[len(parts)-1])); ip != nil {
		return ip.String()
	}
	return ""
}

func (l *ipRateLimiter) middleware(next http.Handler) http.Handler {
	return limitRequests(l, nil, next)
}

// globalKey is the one bucket of a limiter used as a cap across all callers.
const globalKey = "*"

// limitRequests answers 429 once the caller's own bucket is spent, or once all
// callers together have spent the global one. The global cap is the backstop
// for a tunnel that forwards an address its clients can choose: whatever
// bucket a caller lands in, the total stays bounded. A nil global means none.
func limitRequests(perIP, global *ipRateLimiter, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !perIP.allow(clientIP(r)) || (global != nil && !global.allow(globalKey)) {
			w.Header().Set("Retry-After", "60")
			jsonError(w, "rate limit exceeded", http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type contextKey string

const deviceKIDKey contextKey = "device_kid"

// bearerAuthMiddleware validates an Ed25519-signed JWT from the Authorization
// header. Requires the device to have "active" status.
func bearerAuthMiddleware(db *store.Store) func(http.Handler) http.Handler {
	return jwtBearerMiddleware(db, false)
}

// pendingOrActiveBearerMiddleware is like bearerAuthMiddleware but also
// accepts devices in "pending" status (used during pairing approval polling).
func pendingOrActiveBearerMiddleware(db *store.Store) func(http.Handler) http.Handler {
	return jwtBearerMiddleware(db, true)
}

func jwtBearerMiddleware(db *store.Store, allowPending bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authHeader := r.Header.Get("Authorization")
			if !strings.HasPrefix(authHeader, "Bearer ") {
				http.Error(w, `{"error":"unauthorized","message":"missing Authorization header"}`, http.StatusUnauthorized)
				return
			}
			tokenString := strings.TrimPrefix(authHeader, "Bearer ")

			kid, err := auth.ValidateJWT(tokenString, func(kid string) (ed25519.PublicKey, error) {
				var device *store.Device
				var lookupErr error
				if allowPending {
					device, lookupErr = db.GetPendingOrActiveDevice(kid)
				} else {
					device, lookupErr = db.GetActiveDevice(kid)
				}
				if lookupErr != nil {
					return nil, lookupErr
				}
				if device == nil {
					return nil, fmt.Errorf("device not found or revoked")
				}
				return auth.PublicKeyFromBase64(device.PublicKey)
			})

			if err != nil {
				http.Error(w, `{"error":"unauthorized","message":"invalid token"}`, http.StatusUnauthorized)
				return
			}

			db.UpdateDeviceLastSeen(kid)

			ctx := context.WithValue(r.Context(), deviceKIDKey, kid)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
