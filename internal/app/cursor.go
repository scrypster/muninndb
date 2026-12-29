package app

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const (
	CursorVersion    = 1
	DefaultCursorTTL = 24 * time.Hour
)

type CursorPayload struct {
	Ver         int    `json:"v"`
	Vault       string `json:"vt"`
	Incarnation string `json:"inc,omitempty"`
	Op          string `json:"op"`
	ScopeHash   string `json:"sh"`
	FilterHash  string `json:"fh"`
	Dir         string `json:"d"`
	Cutoff      string `json:"co,omitempty"`
	HighKey     string `json:"hk,omitempty"`
	LastKey     string `json:"lk"`
	Expiry      int64  `json:"exp"`
}

type CursorExpectation struct {
	Vault       string
	Incarnation string
	Op          string
	ScopeHash   string
	FilterHash  string
	Dir         string
}

type CursorCodec struct {
	key []byte
	ttl time.Duration
	now func() time.Time
}

func NewCursorCodec(secret []byte, ttl time.Duration, now func() time.Time) *CursorCodec {
	if ttl <= 0 {
		ttl = DefaultCursorTTL
	}
	if now == nil {
		now = time.Now
	}
	key := deriveCursorKey(secret)
	return &CursorCodec{key: key, ttl: ttl, now: now}
}

func deriveCursorKey(secret []byte) []byte {
	if len(secret) == 0 {
		b := make([]byte, 32)
		_, _ = rand.Read(b)
		secret = b
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("muninn-v2-cursor-hmac-key"))
	return mac.Sum(nil)
}

func HashCursorField(parts ...string) string {
	h := sha256.New()
	for i, part := range parts {
		if i > 0 {
			h.Write([]byte{0})
		}
		h.Write([]byte(part))
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

func (c *CursorCodec) Sign(p CursorPayload) (string, error) {
	if p.Vault == "" || p.Op == "" || p.LastKey == "" || p.Dir == "" {
		return "", InvalidArgument("cursor payload missing required fields")
	}
	p.Ver = CursorVersion
	if p.Expiry == 0 {
		p.Expiry = c.now().UTC().Add(c.ttl).Unix()
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return "", fmt.Errorf("marshal cursor: %w", err)
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	sig := c.signEncoded(encoded)
	return encoded + "." + sig, nil
}

func (c *CursorCodec) Verify(token string, want CursorExpectation) (CursorPayload, error) {
	if token == "" {
		return CursorPayload{}, InvalidArgument("cursor is empty", "cursor")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return CursorPayload{}, InvalidArgument("invalid cursor format", "cursor")
	}
	expectedSig := c.signEncoded(parts[0])
	if !hmac.Equal([]byte(expectedSig), []byte(parts[1])) {
		return CursorPayload{}, InvalidArgument("invalid cursor signature", "cursor")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return CursorPayload{}, InvalidArgument("invalid cursor encoding", "cursor")
	}
	var p CursorPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return CursorPayload{}, InvalidArgument("invalid cursor payload", "cursor")
	}
	if p.Ver != CursorVersion {
		return CursorPayload{}, InvalidArgument("unsupported cursor version", "cursor")
	}
	if p.Expiry <= c.now().UTC().Unix() {
		return CursorPayload{}, InvalidArgument("cursor expired", "cursor")
	}
	if p.Op != want.Op {
		return CursorPayload{}, InvalidArgument("cursor does not match operation", "cursor")
	}
	if p.Vault != want.Vault {
		return CursorPayload{}, InvalidArgument("cursor does not match vault", "cursor")
	}
	if p.Incarnation != want.Incarnation {
		return CursorPayload{}, InvalidArgument("cursor is stale for this vault incarnation", "cursor")
	}
	if p.ScopeHash != want.ScopeHash {
		return CursorPayload{}, InvalidArgument("cursor does not match caller scope", "cursor")
	}
	if p.FilterHash != want.FilterHash {
		return CursorPayload{}, InvalidArgument("cursor does not match query filters", "cursor")
	}
	if p.Dir != want.Dir {
		return CursorPayload{}, InvalidArgument("cursor does not match sort direction", "cursor")
	}
	if p.LastKey == "" {
		return CursorPayload{}, InvalidArgument("cursor missing key position", "cursor")
	}
	return p, nil
}

func (c *CursorCodec) signEncoded(encoded string) string {
	mac := hmac.New(sha256.New, c.key)
	mac.Write([]byte(encoded))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
