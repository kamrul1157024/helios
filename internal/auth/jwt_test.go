package auth

import (
	"crypto/ed25519"
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func signClaims(t *testing.T, key ed25519.PrivateKey, kid string, claims jwt.MapClaims) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	token.Header["kid"] = kid
	signed, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func TestValidateJWT(t *testing.T) {
	kp, err := GenerateKeypair("dev1")
	if err != nil {
		t.Fatal(err)
	}
	other, err := GenerateKeypair("dev2")
	if err != nil {
		t.Fatal(err)
	}
	lookup := func(kid string) (ed25519.PublicKey, error) {
		if kid != "dev1" {
			return nil, errors.New("unknown device")
		}
		return kp.PublicKey, nil
	}
	now := time.Now()

	hmac := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"iat": now.Unix(), "exp": now.Add(time.Hour).Unix()})
	hmac.Header["kid"] = "dev1"
	hmacToken, err := hmac.SignedString([]byte(kp.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	none := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{"iat": now.Unix(), "exp": now.Add(time.Hour).Unix()})
	none.Header["kid"] = "dev1"
	noneToken, err := none.SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		token string
		ok    bool
	}{
		{"client-shaped token", signClaims(t, kp.PrivateKey, "dev1", jwt.MapClaims{"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(), "sub": "helios-client"}), true},
		{"expired within leeway", signClaims(t, kp.PrivateKey, "dev1", jwt.MapClaims{"iat": now.Add(-time.Hour).Unix(), "exp": now.Add(-30 * time.Second).Unix()}), true},
		{"expired", signClaims(t, kp.PrivateKey, "dev1", jwt.MapClaims{"iat": now.Add(-2 * time.Hour).Unix(), "exp": now.Add(-time.Hour).Unix()}), false},
		{"no exp", signClaims(t, kp.PrivateKey, "dev1", jwt.MapClaims{"iat": now.Unix()}), false},
		{"no iat", signClaims(t, kp.PrivateKey, "dev1", jwt.MapClaims{"exp": now.Add(time.Hour).Unix()}), false},
		{"lifetime over the cap", signClaims(t, kp.PrivateKey, "dev1", jwt.MapClaims{"iat": now.Unix(), "exp": now.Add(MaxTokenLifetime + time.Hour).Unix()}), false},
		{"not yet valid", signClaims(t, kp.PrivateKey, "dev1", jwt.MapClaims{"iat": now.Unix(), "nbf": now.Add(time.Hour).Unix(), "exp": now.Add(2 * time.Hour).Unix()}), false},
		{"signed by another key", signClaims(t, other.PrivateKey, "dev1", jwt.MapClaims{"iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}), false},
		{"unknown kid", signClaims(t, kp.PrivateKey, "dev9", jwt.MapClaims{"iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}), false},
		{"no kid", signClaims(t, kp.PrivateKey, "", jwt.MapClaims{"iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}), false},
		{"HS256 keyed with the public key", hmacToken, false},
		{"alg none", noneToken, false},
		{"garbage", "not.a.jwt", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kid, err := ValidateJWT(tc.token, lookup)
			if tc.ok && (err != nil || kid != "dev1") {
				t.Fatalf("want accepted as dev1, got kid=%q err=%v", kid, err)
			}
			if !tc.ok && err == nil {
				t.Fatalf("want rejected, got kid=%q", kid)
			}
		})
	}
}
