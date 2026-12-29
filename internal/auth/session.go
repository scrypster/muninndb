package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const sessionTTL = 24 * time.Hour

// ErrEmptySessionSecret is returned when a session token is requested under an
// empty signing secret. No token is ever issued or accepted under one.
var (
	ErrEmptySessionSecret = errors.New("auth: session secret is empty")
	ErrSessionInvalid     = errors.New("admin session is invalid")
	ErrSessionExpired     = errors.New("admin session has expired")
	ErrSessionRevoked     = errors.New("admin session has been revoked")
	ErrSessionLoggedOut   = fmt.Errorf("%w: logout", ErrSessionRevoked)
)

type SessionClaims struct {
	Username  string
	ExpiresAt time.Time
	Nonce     string
}

func NewSessionToken(username string, secret []byte) (string, error) {
	return NewSessionTokenWithTTL(username, secret, sessionTTL)
}

func NewSessionTokenWithTTL(username string, secret []byte, ttl time.Duration) (string, error) {
	if len(secret) == 0 {
		return "", ErrEmptySessionSecret
	}
	if ttl <= 0 {
		ttl = sessionTTL
	}
	var nonceBytes [16]byte
	if _, err := rand.Read(nonceBytes[:]); err != nil {
		return "", err
	}
	expiry := time.Now().Add(ttl).Unix()
	payload := username + "|" + strconv.FormatInt(expiry, 10) + "|" + hex.EncodeToString(nonceBytes[:])
	encoded := base64.RawURLEncoding.EncodeToString([]byte(payload))
	sig := computeHMAC(encoded, secret)
	return encoded + "." + sig, nil
}

func ParseSessionToken(token string, secret []byte) (SessionClaims, error) {
	return ParseSessionTokenAt(token, secret, time.Now())
}

func ParseSessionTokenAt(token string, secret []byte, now time.Time) (SessionClaims, error) {
	if len(secret) == 0 {
		return SessionClaims{}, ErrSessionInvalid
	}
	parts := strings.SplitN(token, ".", 2)
	if len(parts) != 2 {
		return SessionClaims{}, ErrSessionInvalid
	}
	encoded, sig := parts[0], parts[1]
	computed := computeHMAC(encoded, secret)
	if !hmac.Equal([]byte(computed), []byte(sig)) {
		return SessionClaims{}, ErrSessionInvalid
	}
	payload, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return SessionClaims{}, ErrSessionInvalid
	}
	fields := strings.Split(string(payload), "|")
	if len(fields) != 2 && len(fields) != 3 {
		return SessionClaims{}, ErrSessionInvalid
	}
	username := fields[0]
	if username == "" {
		return SessionClaims{}, ErrSessionInvalid
	}
	expiry, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return SessionClaims{}, ErrSessionInvalid
	}
	var nonce string
	if len(fields) == 3 {
		if fields[2] == "" {
			return SessionClaims{}, ErrSessionInvalid
		}
		nonce = fields[2]
	}
	if now.Unix() >= expiry {
		return SessionClaims{}, ErrSessionExpired
	}
	return SessionClaims{
		Username:  username,
		ExpiresAt: time.Unix(expiry, 0),
		Nonce:     nonce,
	}, nil
}

// validateSessionToken verifies the HMAC and expiry. Returns true if valid.
func validateSessionToken(token string, secret []byte) bool {
	_, err := ParseSessionToken(token, secret)
	return err == nil
}

func adminSessionTokenHash(token string) [16]byte {
	sum := sha256.Sum256([]byte(token))
	var out [16]byte
	copy(out[:], sum[:16])
	return out
}

func AdminSessionPrincipal(token string) string {
	if token == "" {
		return ""
	}
	h := adminSessionTokenHash(token)
	return "admin:" + hex.EncodeToString(h[:])
}

func APIKeyPrincipal(storageHash []byte) string {
	if len(storageHash) == 0 {
		return ""
	}
	return "key:" + hex.EncodeToString(storageHash)
}

func CapabilityPrincipal(storageHash []byte) string {
	if len(storageHash) == 0 {
		return ""
	}
	return "cap:" + hex.EncodeToString(storageHash)
}

func TokenPrincipal(token string) string {
	if token == "" {
		return ""
	}
	if after, ok := strings.CutPrefix(token, "mk_"); ok {
		if raw, err := base64.RawURLEncoding.DecodeString(after); err == nil && len(raw) == 32 {
			sum := sha256.Sum256(raw)
			return APIKeyPrincipal(sum[:16])
		}
	}
	if after, ok := strings.CutPrefix(token, "cap_"); ok {
		if raw, err := base64.RawURLEncoding.DecodeString(after); err == nil && len(raw) == 32 {
			sum := sha256.Sum256(raw)
			return CapabilityPrincipal(sum[:16])
		}
	}
	sum := sha256.Sum256([]byte(token))
	return "tok:" + hex.EncodeToString(sum[:16])
}

func computeHMAC(data string, secret []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(data))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// GenerateSecret creates a 32-byte random secret for session signing.
// Call once at startup and persist to the data directory.
func GenerateSecret() ([]byte, error) {
	b := make([]byte, 32)
	_, err := rand.Read(b)
	return b, err
}
