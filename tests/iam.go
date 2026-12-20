package tests

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/golang-jwt/jwt/v5"
	"hanzo.ai/base/tools/security"
)

// IAM signs tokens the way Hanzo IAM puts them on the wire (pure post-quantum
// MLDSA65 by default, with the key id in the header) and serves the JWKS that
// verifies them at URL, which is what an app's apis.StoreKeyJWKSURL names.
type IAM struct {
	URL    string
	kid    string
	pqKey  *mldsa65.PrivateKey
	rsaKey *rsa.PrivateKey
	ecKey  *ecdsa.PrivateKey
}

const (
	iamKeyID       = "iam-test-mldsa65"
	iamLegacyRSAID = "iam-test-rsa"
	iamLegacyECID  = "iam-test-ec"
)

// NewIAM starts a pure post-quantum (MLDSA65) IAM for one test.
func NewIAM(t testing.TB) *IAM {
	t.Helper()

	pub, priv, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	jwks := map[string]any{"keys": []map[string]any{{
		"kty": "MLDSA",
		"kid": iamKeyID,
		"alg": security.AlgMLDSA65,
		"use": "sig",
		"x":   base64.RawURLEncoding.EncodeToString(pub.Bytes()),
	}}}

	return &IAM{URL: serveTestIAMJWKS(t, jwks), kid: iamKeyID, pqKey: priv}
}

// NewLegacyRSAIAM starts a legacy classical RS256 IAM for tests that verify
// fail-closed classical rejection or explicit StoreKeyAllowLegacyClassicalCrypto opt-in.
func NewLegacyRSAIAM(t testing.TB) *IAM {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	jwks := map[string]any{"keys": []map[string]any{{
		"kty": "RSA",
		"kid": iamLegacyRSAID,
		"alg": "RS256",
		"use": "sig",
		"n":   base64.RawURLEncoding.EncodeToString(key.PublicKey.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.PublicKey.E)).Bytes()),
	}}}

	return &IAM{URL: serveTestIAMJWKS(t, jwks), kid: iamLegacyRSAID, rsaKey: key}
}

// NewLegacyECDSAIAM starts a legacy classical ES256 IAM for tests that verify
// fail-closed classical rejection or explicit StoreKeyAllowLegacyClassicalCrypto opt-in.
func NewLegacyECDSAIAM(t testing.TB) *IAM {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	jwks := map[string]any{"keys": []map[string]any{{
		"kty": "EC",
		"kid": iamLegacyECID,
		"alg": "ES256",
		"use": "sig",
		"crv": "P-256",
		"x":   base64.RawURLEncoding.EncodeToString(key.PublicKey.X.Bytes()),
		"y":   base64.RawURLEncoding.EncodeToString(key.PublicKey.Y.Bytes()),
	}}}

	return &IAM{URL: serveTestIAMJWKS(t, jwks), kid: iamLegacyECID, ecKey: key}
}

func serveTestIAMJWKS(t testing.TB, jwks map[string]any) string {
	t.Helper()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(jwks)
	}))
	t.Cleanup(ts.Close)

	// A process caches a JWKS document by its address, and a closed test
	// server's port is soon another's: two IAMs at one address would read each
	// other's keys. A path of its own keeps every IAM's address its own.
	return ts.URL + "/" + rand.Text() + "/jwks"
}

// Token signs claims, valid for the next hour.
func (i *IAM) Token(t testing.TB, claims jwt.MapClaims) string {
	t.Helper()

	signed := jwt.MapClaims{"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()}
	for k, v := range claims {
		signed[k] = v
	}

	var (
		jt  *jwt.Token
		key any
	)
	switch {
	case i.pqKey != nil:
		jt = jwt.NewWithClaims(security.SigningMethodMLDSA65, signed)
		key = i.pqKey
	case i.rsaKey != nil:
		jt = jwt.NewWithClaims(jwt.SigningMethodRS256, signed)
		key = i.rsaKey
	case i.ecKey != nil:
		jt = jwt.NewWithClaims(jwt.SigningMethodES256, signed)
		key = i.ecKey
	default:
		t.Fatal("tests.IAM has no signing key")
	}
	jt.Header["kid"] = i.kid

	token, err := jt.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return token
}
