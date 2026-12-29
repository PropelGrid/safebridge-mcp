// Package license checks SAFEBRIDGE_LICENSE_KEY offline.
//
// A key is base64url(payload) + "." + base64url(signature), where payload is
// {"sub":"customer","exp":unixSeconds} signed with Ed25519.
package license

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// PublicKey is the base64 Ed25519 key that issues licences. Release builds set it with
// -ldflags "-X github.com/propelgrid/safebridge-mcp/internal/license.PublicKey=...".
// While it is empty no licence is valid, so writes stay off.
var PublicKey string

type Claims struct {
	Subject string `json:"sub"`
	Expires int64  `json:"exp"`
}

func Verify(key string, now time.Time) (*Claims, error) {
	if key == "" {
		return nil, errors.New("SAFEBRIDGE_LICENSE_KEY is not set")
	}
	pub, err := base64.StdEncoding.DecodeString(PublicKey)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return nil, errors.New("this build has no licence public key")
	}
	p, s, ok := strings.Cut(strings.TrimSpace(key), ".")
	payload, err1 := base64.RawURLEncoding.DecodeString(p)
	sig, err2 := base64.RawURLEncoding.DecodeString(s)
	if !ok || err1 != nil || err2 != nil || !ed25519.Verify(pub, payload, sig) {
		return nil, errors.New("SAFEBRIDGE_LICENSE_KEY is not valid")
	}
	var c Claims
	if err := json.Unmarshal(payload, &c); err != nil || c.Expires == 0 {
		return nil, errors.New("SAFEBRIDGE_LICENSE_KEY is not valid")
	}
	if !now.Before(time.Unix(c.Expires, 0)) {
		return nil, errors.New("SAFEBRIDGE_LICENSE_KEY has expired")
	}
	return &c, nil
}
