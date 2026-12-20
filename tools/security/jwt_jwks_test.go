package security

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/golang-jwt/jwt/v5"
)

func generateTestMLDSA65Key(t *testing.T) (*mldsa65.PublicKey, *mldsa65.PrivateKey) {
	t.Helper()
	pub, priv, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func generateTestRSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func generateTestECKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func serveMLDSAJWKS(t *testing.T, pub *mldsa65.PublicKey, kid string) *httptest.Server {
	t.Helper()
	return serveRawJWKS(t, []map[string]any{{
		"kty": "MLDSA",
		"kid": kid,
		"alg": AlgMLDSA65,
		"use": "sig",
		"x":   base64.RawURLEncoding.EncodeToString(pub.Bytes()),
	}})
}

func serveRSAJWKS(t *testing.T, key *rsa.PublicKey, kid, alg string) *httptest.Server {
	t.Helper()
	return serveRawJWKS(t, []map[string]any{{
		"kty": "RSA",
		"kid": kid,
		"alg": alg,
		"use": "sig",
		"n":   base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}})
}

func serveECJWKS(t *testing.T, key *ecdsa.PublicKey, kid, alg string) *httptest.Server {
	t.Helper()
	return serveRawJWKS(t, []map[string]any{{
		"kty": "EC",
		"kid": kid,
		"alg": alg,
		"use": "sig",
		"crv": "P-256",
		"x":   base64.RawURLEncoding.EncodeToString(key.X.Bytes()),
		"y":   base64.RawURLEncoding.EncodeToString(key.Y.Bytes()),
	}})
}

func serveRawJWKS(t *testing.T, keys []map[string]any) *httptest.Server {
	t.Helper()
	jwks := map[string]any{"keys": keys}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(jwks)
	}))
	t.Cleanup(ts.Close)
	return ts
}

func TestJWKPublicKey(t *testing.T) {
	privKey := generateTestRSAKey(t)

	k := &JWK{
		Kty: "RSA",
		Kid: "test-kid",
		Alg: "RS256",
		N:   base64.RawURLEncoding.EncodeToString(privKey.PublicKey.N.Bytes()),
		E:   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(privKey.PublicKey.E)).Bytes()),
	}

	pubKey, err := k.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	if pubKey.N.Cmp(privKey.PublicKey.N) != 0 {
		t.Fatal("public key modulus mismatch")
	}
	if pubKey.E != privKey.PublicKey.E {
		t.Fatal("public key exponent mismatch")
	}
}

func TestJWKPublicKey_UnsupportedKty(t *testing.T) {
	k := &JWK{Kty: "EC"}
	_, err := k.PublicKey()
	if err == nil {
		t.Fatal("expected error for unsupported key type")
	}
}

func TestJWKVerifyKey_MLDSA65(t *testing.T) {
	pub, _ := generateTestMLDSA65Key(t)

	k := &JWK{
		Kty: "MLDSA",
		Kid: "pq-kid",
		Alg: AlgMLDSA65,
		X:   base64.RawURLEncoding.EncodeToString(pub.Bytes()),
	}

	got, err := k.VerifyKey()
	if err != nil {
		t.Fatalf("VerifyKey(MLDSA65) failed: %v", err)
	}
	pk, ok := got.(*mldsa65.PublicKey)
	if !ok {
		t.Fatalf("expected *mldsa65.PublicKey, got %T", got)
	}
	if string(pk.Bytes()) != string(pub.Bytes()) {
		t.Fatal("reconstructed ML-DSA-65 public key bytes mismatch")
	}

	// Malformed MLDSA key length must be rejected.
	bad := &JWK{Kty: "MLDSA", Alg: AlgMLDSA65, X: base64.RawURLEncoding.EncodeToString([]byte("short"))}
	if _, err := bad.VerifyKey(); err == nil {
		t.Fatal("expected error for short ML-DSA-65 public key")
	}
}

func TestParseJWTWithJWKS_MLDSA65Default(t *testing.T) {
	pub, priv := generateTestMLDSA65Key(t)
	kid := "pq-kid-1"

	ts := serveMLDSAJWKS(t, pub, kid)

	claims := jwt.MapClaims{
		"sub":   "user-123",
		"owner": "org-456",
		"email": "test@example.com",
		"name":  "Test User",
		"exp":   time.Now().Add(time.Hour).Unix(),
		"iat":   time.Now().Unix(),
	}
	token := jwt.NewWithClaims(SigningMethodMLDSA65, claims)
	token.Header["kid"] = kid

	tokenStr, err := token.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}

	parsed, err := ParseJWTWithJWKS(context.Background(), tokenStr, ts.URL, nil)
	if err != nil {
		t.Fatalf("ParseJWTWithJWKS(MLDSA65) failed: %v", err)
	}

	if sub, _ := parsed["sub"].(string); sub != "user-123" {
		t.Fatalf("expected sub=user-123, got %q", sub)
	}
	if owner, _ := parsed["owner"].(string); owner != "org-456" {
		t.Fatalf("expected owner=org-456, got %q", owner)
	}
	if email, _ := parsed["email"].(string); email != "test@example.com" {
		t.Fatalf("expected email=test@example.com, got %q", email)
	}
}

func TestParseJWTWithJWKS_RejectsRS256ByDefault_AllowsExplicitOptIn(t *testing.T) {
	privKey := generateTestRSAKey(t)
	kid := "rsa-kid-1"
	ts := serveRSAJWKS(t, &privKey.PublicKey, kid, "RS256")

	claims := jwt.MapClaims{
		"sub": "user-rsa",
		"exp": time.Now().Add(time.Hour).Unix(),
		"iat": time.Now().Unix(),
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	token.Header["kid"] = kid
	tokenStr, err := token.SignedString(privKey)
	if err != nil {
		t.Fatal(err)
	}

	// Default posture MUST reject RS256 fail-closed.
	if _, err := ParseJWTWithJWKS(context.Background(), tokenStr, ts.URL, nil); err == nil {
		t.Fatal("expected RS256 token to be rejected by default pure-PQ policy")
	}

	// Explicit WithLegacyClassicalCrypto opt-in accepts RS256.
	parsed, err := ParseJWTWithJWKS(context.Background(), tokenStr, ts.URL, nil, WithLegacyClassicalCrypto())
	if err != nil {
		t.Fatalf("expected RS256 token to verify with WithLegacyClassicalCrypto(): %v", err)
	}
	if sub, _ := parsed["sub"].(string); sub != "user-rsa" {
		t.Fatalf("expected sub=user-rsa, got %q", sub)
	}
}

func TestParseJWTWithJWKS_RejectsES256ByDefault_AllowsExplicitOptIn(t *testing.T) {
	privKey := generateTestECKey(t)
	kid := "ec-kid-1"
	ts := serveECJWKS(t, &privKey.PublicKey, kid, "ES256")

	claims := jwt.MapClaims{
		"sub": "user-ec",
		"exp": time.Now().Add(time.Hour).Unix(),
		"iat": time.Now().Unix(),
	}
	token := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	token.Header["kid"] = kid
	tokenStr, err := token.SignedString(privKey)
	if err != nil {
		t.Fatal(err)
	}

	// Default posture MUST reject ES256 fail-closed.
	if _, err := ParseJWTWithJWKS(context.Background(), tokenStr, ts.URL, nil); err == nil {
		t.Fatal("expected ES256 token to be rejected by default pure-PQ policy")
	}

	// Explicit WithLegacyClassicalCrypto opt-in accepts ES256.
	parsed, err := ParseJWTWithJWKS(context.Background(), tokenStr, ts.URL, nil, WithLegacyClassicalCrypto())
	if err != nil {
		t.Fatalf("expected ES256 token to verify with WithLegacyClassicalCrypto(): %v", err)
	}
	if sub, _ := parsed["sub"].(string); sub != "user-ec" {
		t.Fatalf("expected sub=user-ec, got %q", sub)
	}
}

func TestParseJWTWithJWKS_Cached(t *testing.T) {
	pub, priv := generateTestMLDSA65Key(t)
	kid := "cached-kid"

	ts := serveMLDSAJWKS(t, pub, kid)

	claims := jwt.MapClaims{
		"sub": "user-abc",
		"exp": time.Now().Add(time.Hour).Unix(),
		"iat": time.Now().Unix(),
	}
	token := jwt.NewWithClaims(SigningMethodMLDSA65, claims)
	token.Header["kid"] = kid

	tokenStr, err := token.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}

	cache := NewJWKSCache(5 * time.Minute)

	// First call — fetches from server.
	parsed, err := ParseJWTWithJWKS(context.Background(), tokenStr, ts.URL, cache)
	if err != nil {
		t.Fatalf("first call failed: %v", err)
	}
	if sub, _ := parsed["sub"].(string); sub != "user-abc" {
		t.Fatalf("expected sub=user-abc, got %q", sub)
	}

	// Close the server — second call should use cache.
	ts.Close()

	parsed, err = ParseJWTWithJWKS(context.Background(), tokenStr, ts.URL, cache)
	if err != nil {
		t.Fatalf("cached call failed: %v", err)
	}
	if sub, _ := parsed["sub"].(string); sub != "user-abc" {
		t.Fatalf("expected sub=user-abc 2nd call, got %q", sub)
	}
}

func TestParseJWTWithJWKS_ExpiredToken(t *testing.T) {
	pub, priv := generateTestMLDSA65Key(t)
	kid := "exp-kid"

	ts := serveMLDSAJWKS(t, pub, kid)

	claims := jwt.MapClaims{
		"sub": "user-exp",
		"exp": time.Now().Add(-time.Hour).Unix(), // expired
		"iat": time.Now().Add(-2 * time.Hour).Unix(),
	}
	token := jwt.NewWithClaims(SigningMethodMLDSA65, claims)
	token.Header["kid"] = kid

	tokenStr, err := token.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}

	_, err = ParseJWTWithJWKS(context.Background(), tokenStr, ts.URL, nil)
	if err == nil {
		t.Fatal("expected error for expired token")
	}
}

func TestParseJWTWithJWKS_WrongKey(t *testing.T) {
	_, signingPriv := generateTestMLDSA65Key(t)
	wrongPub, _ := generateTestMLDSA65Key(t)
	kid := "wrong-kid"

	// Serve the wrong key's public key.
	ts := serveMLDSAJWKS(t, wrongPub, kid)

	claims := jwt.MapClaims{
		"sub": "user-wrong",
		"exp": time.Now().Add(time.Hour).Unix(),
		"iat": time.Now().Unix(),
	}
	token := jwt.NewWithClaims(SigningMethodMLDSA65, claims)
	token.Header["kid"] = kid

	tokenStr, err := token.SignedString(signingPriv)
	if err != nil {
		t.Fatal(err)
	}

	_, err = ParseJWTWithJWKS(context.Background(), tokenStr, ts.URL, nil)
	if err == nil {
		t.Fatal("expected error for token signed with wrong key")
	}
}

func TestParseJWTWithJWKS_MissingKid(t *testing.T) {
	_, priv := generateTestMLDSA65Key(t)

	claims := jwt.MapClaims{
		"sub": "user-nokid",
		"exp": time.Now().Add(time.Hour).Unix(),
		"iat": time.Now().Unix(),
	}
	token := jwt.NewWithClaims(SigningMethodMLDSA65, claims)

	tokenStr, err := token.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}

	_, err = ParseJWTWithJWKS(context.Background(), tokenStr, "http://localhost/jwks", nil)
	if err == nil {
		t.Fatal("expected error for missing kid")
	}
}

func TestParseJWTWithJWKS_EmptyInputs(t *testing.T) {
	_, err := ParseJWTWithJWKS(context.Background(), "", "http://example.com", nil)
	if err == nil {
		t.Fatal("expected error for empty token")
	}

	_, err = ParseJWTWithJWKS(context.Background(), "some.token.here", "", nil)
	if err == nil {
		t.Fatal("expected error for empty JWKS URL")
	}
}

func TestJWKSCache_Eviction(t *testing.T) {
	cache := NewJWKSCache(1 * time.Millisecond)

	pub, _ := generateTestMLDSA65Key(t)
	kid := "evict-kid"

	ts := serveMLDSAJWKS(t, pub, kid)
	defer ts.Close()

	_, err := cache.FetchKey(context.Background(), ts.URL, kid)
	if err != nil {
		t.Fatal(err)
	}

	time.Sleep(5 * time.Millisecond)

	key, err := cache.FetchKey(context.Background(), ts.URL, kid)
	if err != nil {
		t.Fatal(err)
	}
	if key.Kid != kid {
		t.Fatalf("expected kid=%q, got %q", kid, key.Kid)
	}
}

func TestAnUnpublishedKidIsNotAFetch(t *testing.T) {
	pub, _ := generateTestMLDSA65Key(t)

	var fetches atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		x := base64.RawURLEncoding.EncodeToString(pub.Bytes())
		fmt.Fprintf(w, `{"keys":[{"kty":"MLDSA","kid":"real","use":"sig","alg":"MLDSA65","x":%q}]}`, x)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	cache := NewJWKSCache(5 * time.Minute)
	for i := 0; i < 50; i++ {
		if _, err := cache.FetchKey(context.Background(), ts.URL, fmt.Sprintf("made-up-%d", i)); err == nil {
			t.Fatal("a kid the issuer does not publish was accepted")
		}
	}

	if got := fetches.Load(); got != 1 {
		t.Fatalf("50 unpublished kids asked the issuer %d times, want 1", got)
	}

	if _, err := cache.FetchKey(context.Background(), ts.URL, "real"); err != nil {
		t.Fatalf("the published kid was not found: %v", err)
	}
	if got := fetches.Load(); got != 1 {
		t.Fatalf("the published kid cost another fetch: %d", got)
	}
}

func TestConcurrentLookupsShareOneFetch(t *testing.T) {
	pub, _ := generateTestMLDSA65Key(t)

	var fetches atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		time.Sleep(20 * time.Millisecond)
		x := base64.RawURLEncoding.EncodeToString(pub.Bytes())
		fmt.Fprintf(w, `{"keys":[{"kty":"MLDSA","kid":"rolled","use":"sig","alg":"MLDSA65","x":%q}]}`, x)
	}))
	defer ts.Close()

	cache := NewJWKSCache(5 * time.Minute)
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := cache.FetchKey(context.Background(), ts.URL, "rolled"); err != nil {
				t.Errorf("lookup failed: %v", err)
			}
		}()
	}
	wg.Wait()

	if got := fetches.Load(); got != 1 {
		t.Fatalf("32 concurrent lookups asked the issuer %d times, want 1", got)
	}
}
