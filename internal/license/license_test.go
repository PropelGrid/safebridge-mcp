package license

import (
	"crypto/ed25519"
	"encoding/base64"
	"testing"
	"time"
)

func TestVerify(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	_, otherPriv, _ := ed25519.GenerateKey(nil)
	sign := func(k ed25519.PrivateKey, payload string) string {
		return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." +
			base64.RawURLEncoding.EncodeToString(ed25519.Sign(k, []byte(payload)))
	}
	now := time.Unix(1000, 0)
	good := sign(priv, `{"sub":"acme","exp":2000}`)

	if _, err := Verify(good, now); err == nil {
		t.Error("a build without a public key must accept nothing")
	}
	PublicKey = base64.StdEncoding.EncodeToString(pub)
	defer func() { PublicKey = "" }()

	if c, err := Verify(good, now); err != nil || c.Subject != "acme" {
		t.Errorf("good key: %v %v", c, err)
	}
	for name, key := range map[string]string{
		"empty":        "",
		"garbage":      "abc",
		"wrong signer": sign(otherPriv, `{"sub":"acme","exp":2000}`),
		"expired":      sign(priv, `{"sub":"acme","exp":1000}`),
		"no expiry":    sign(priv, `{"sub":"acme"}`),
		"swapped":      base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"x","exp":9999}`)) + good[len(good)-87:],
	} {
		if _, err := Verify(key, now); err == nil {
			t.Errorf("%s key was accepted", name)
		}
	}
}
