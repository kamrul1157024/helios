package store

import (
	"fmt"
	"time"
)

type PairingToken struct {
	Token     string  `json:"token"`
	Status    string  `json:"status"`
	ClaimedBy *string `json:"claimed_by,omitempty"`
	ExpiresAt string  `json:"expires_at"`
	CreatedAt string  `json:"created_at"`
}

func (s *Store) CreatePairingToken(token string, expiresAt time.Time) error {
	_, err := s.db.Exec(
		`INSERT INTO pairing_tokens (token, expires_at) VALUES (?, ?)`,
		token, expiresAt.UTC().Format(time.RFC3339),
	)
	return err
}

// nowRFC3339 is the current time in the format expires_at is stored in. The
// comparison has to be between strings of one format: SQLite's datetime('now')
// writes a space where RFC 3339 writes a 'T', and 'T' sorts after ' ', so a
// token compared against it stayed valid until the end of its UTC day.
func nowRFC3339() string {
	return time.Now().UTC().Format(time.RFC3339)
}

// ClaimPairingToken atomically validates and claims a token.
// Returns error if token doesn't exist, is expired, or already claimed.
func (s *Store) ClaimPairingToken(token, kid string) error {
	result, err := s.db.Exec(
		`UPDATE pairing_tokens
		 SET status = 'claimed', claimed_by = ?
		 WHERE token = ? AND status = 'pending' AND expires_at > ?`,
		kid, token, nowRFC3339(),
	)
	if err != nil {
		return fmt.Errorf("claim token: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("claim token: %w", err)
	}
	if rows == 0 {
		return fmt.Errorf("token invalid, expired, or already claimed")
	}
	return nil
}

// CleanExpiredPairingTokens removes tokens that have expired.
func (s *Store) CleanExpiredPairingTokens() error {
	_, err := s.db.Exec(
		`DELETE FROM pairing_tokens WHERE expires_at < ?`, nowRFC3339(),
	)
	return err
}
