package store

import (
	"testing"
	"time"
)

func TestClaimPairingToken_ExpiredTokenIsRefused(t *testing.T) {
	s := setupTestStore(t)

	// Expired a minute ago, on the same UTC day: the case a text comparison
	// between RFC 3339 and SQLite's datetime('now') got wrong, since 'T' sorts
	// after ' ' and kept the token alive until midnight.
	if err := s.CreatePairingToken("stale", time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimPairingToken("stale", "dev1"); err == nil {
		t.Fatal("an expired pairing token was claimed")
	}

	if err := s.CleanExpiredPairingTokens(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM pairing_tokens WHERE token = 'stale'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("cleanup kept an expired pairing token")
	}
}

func TestClaimPairingToken_SingleUse(t *testing.T) {
	s := setupTestStore(t)

	if err := s.CreatePairingToken("fresh", time.Now().Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimPairingToken("fresh", "dev1"); err != nil {
		t.Fatalf("first claim: %v", err)
	}
	if err := s.ClaimPairingToken("fresh", "dev2"); err == nil {
		t.Fatal("a pairing token was claimed twice")
	}
}
