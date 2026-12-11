// SPDX-License-Identifier: AGPL-3.0-or-later
package oidcprovider

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"testing"
)

func TestJWKSCoordinatesRoundTrip(t *testing.T) {
	for i := 0; i < 64; i++ {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		kid, err := keyThumbprint(key)
		if err != nil {
			t.Fatal(err)
		}
		p := &Provider{privateKey: key, kid: kid, issuer: "https://crucible.example"}
		raw, err := p.JWKS()
		if err != nil {
			t.Fatal(err)
		}
		var set struct {
			Keys []struct{ X, Y string } `json:"keys"`
		}
		if err := json.Unmarshal(raw, &set); err != nil || len(set.Keys) != 1 {
			t.Fatalf("bad JWKS: %v %s", err, raw)
		}
		x, _ := base64.RawURLEncoding.DecodeString(set.Keys[0].X)
		y, _ := base64.RawURLEncoding.DecodeString(set.Keys[0].Y)
		if len(x) != 32 || len(y) != 32 {
			t.Fatalf("coordinates must be 32 bytes, got %d and %d", len(x), len(y))
		}
		point := append(append([]byte{0x04}, x...), y...)
		pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), point)
		if err != nil {
			t.Fatalf("JWKS point is not a valid key: %v", err)
		}
		if !pub.Equal(&key.PublicKey) {
			t.Fatal("JWKS public key does not match the signing key")
		}
	}
}
