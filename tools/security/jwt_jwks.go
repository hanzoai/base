package security

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/sync/singleflight"

	"hanzo.ai/base/tools/cache"
	"hanzo.ai/base/tools/zappq"
)

// AlgMLDSA65 is the JOSE `alg` value for FIPS 204 ML-DSA-65 (NIST security
// level 3), the default pure post-quantum JWT signing algorithm.
const AlgMLDSA65 = "MLDSA65"

type signingMethodMLDSA65 struct{}

// SigningMethodMLDSA65 implements jwt.SigningMethod for pure FIPS 204 ML-DSA-65
// over the JWS signing input (empty context, deterministic signing). It uses the
// same CIRCL ML-DSA-65 public/private key types as Hanzo IAM and hanzo.ai/authz.
var SigningMethodMLDSA65 jwt.SigningMethod = signingMethodMLDSA65{}

func init() {
	jwt.RegisterSigningMethod(AlgMLDSA65, func() jwt.SigningMethod { return SigningMethodMLDSA65 })
}

func (signingMethodMLDSA65) Alg() string { return AlgMLDSA65 }

func (signingMethodMLDSA65) Sign(signingString string, key any) ([]byte, error) {
	sk, ok := key.(*mldsa65.PrivateKey)
	if !ok || sk == nil {
		return nil, jwt.ErrInvalidKeyType
	}
	sig := make([]byte, mldsa65.SignatureSize)
	if err := mldsa65.SignTo(sk, []byte(signingString), nil, false, sig); err != nil {
		return nil, err
	}
	return sig, nil
}

func (signingMethodMLDSA65) Verify(signingString string, sig []byte, key any) error {
	pk, ok := key.(*mldsa65.PublicKey)
	if !ok || pk == nil {
		return jwt.ErrInvalidKeyType
	}
	if len(sig) != mldsa65.SignatureSize {
		return jwt.ErrSignatureInvalid
	}
	if !mldsa65.Verify(pk, []byte(signingString), nil, sig) {
		return jwt.ErrSignatureInvalid
	}
	return nil
}

// JWKSVerifyOption configures optional verification behavior on ParseJWTWithJWKS.
type JWKSVerifyOption func(*jwksVerifyConfig)

type jwksVerifyConfig struct {
	allowLegacyClassical bool
}

// WithLegacyClassicalCrypto explicitly opts into verifying legacy classical
// JWT algorithms (RS256, RS384, RS512, ES256, ES384, ES512) alongside MLDSA65.
//
// WARNING: Classical RSA and ECDSA signatures are quantum-vulnerable and
// rejected fail-closed by default. Enable this option ONLY for explicit,
// time-bounded migration windows against legacy issuers.
func WithLegacyClassicalCrypto() JWKSVerifyOption {
	return func(c *jwksVerifyConfig) { c.allowLegacyClassical = true }
}

// JWK represents a JSON Web Key supporting pure post-quantum ML-DSA-65
// ("kty": "MLDSA", "alg": "MLDSA65", raw base64url public key in "x") as well
// as legacy classical RSA and EC keys when explicitly opted in.
type JWK struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	E   string `json:"e"`
	N   string `json:"n"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

// PublicKey reconstructs an RSA public key from the JWK.
func (k *JWK) PublicKey() (*rsa.PublicKey, error) {
	if k.Kty != "RSA" {
		return nil, fmt.Errorf("unsupported key type %q, expected RSA", k.Kty)
	}

	exponent, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(k.E, "="))
	if err != nil || len(exponent) == 0 || len(exponent) > 8 {
		return nil, fmt.Errorf("decode exponent: %v", err)
	}
	e := 0
	for _, b := range exponent {
		e = e<<8 | int(b)
	}
	if e < 3 || e%2 == 0 {
		return nil, fmt.Errorf("invalid RSA exponent %d", e)
	}

	modulus, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(k.N, "="))
	if err != nil || len(modulus) == 0 {
		return nil, fmt.Errorf("decode modulus: %v", err)
	}

	return &rsa.PublicKey{
		E: e,
		N: big.NewInt(0).SetBytes(modulus),
	}, nil
}

// VerifyKey reconstructs the verification public key for MLDSA, RSA, or EC JWKs.
func (k *JWK) VerifyKey() (crypto.PublicKey, error) {
	switch k.Kty {
	case "MLDSA":
		if k.Alg != "" && k.Alg != AlgMLDSA65 {
			return nil, fmt.Errorf("unsupported MLDSA alg %q, expected %s", k.Alg, AlgMLDSA65)
		}
		raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(k.X, "="))
		if err != nil {
			return nil, fmt.Errorf("decode MLDSA public key: %w", err)
		}
		if len(raw) != mldsa65.PublicKeySize {
			return nil, fmt.Errorf("invalid MLDSA65 public key length %d, want %d", len(raw), mldsa65.PublicKeySize)
		}
		pk := new(mldsa65.PublicKey)
		if err := pk.UnmarshalBinary(raw); err != nil {
			return nil, fmt.Errorf("unmarshal MLDSA65 public key: %w", err)
		}
		return pk, nil

	case "RSA":
		return k.PublicKey()

	case "EC":
		var curve elliptic.Curve
		switch k.Crv {
		case "P-256":
			curve = elliptic.P256()
		case "P-384":
			curve = elliptic.P384()
		case "P-521":
			curve = elliptic.P521()
		default:
			return nil, fmt.Errorf("unsupported EC curve %q", k.Crv)
		}
		xb, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(k.X, "="))
		if err != nil || len(xb) == 0 {
			return nil, fmt.Errorf("decode EC x coordinate: %v", err)
		}
		yb, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(k.Y, "="))
		if err != nil || len(yb) == 0 {
			return nil, fmt.Errorf("decode EC y coordinate: %v", err)
		}
		x := big.NewInt(0).SetBytes(xb)
		y := big.NewInt(0).SetBytes(yb)
		if !curve.IsOnCurve(x, y) {
			return nil, errors.New("EC public key point is not on curve")
		}
		return &ecdsa.PublicKey{Curve: curve, X: x, Y: y}, nil

	default:
		return nil, fmt.Errorf("unsupported key type %q", k.Kty)
	}
}

// JWKSCache caches fetched JWKS keys with a configurable TTL.
// Backed by cache.TTL (luxfi/cache LRU + time-based expiration).
type JWKSCache struct {
	keys     *cache.TTL[string, *JWK]     // keyed by "jwksURL#kid"
	docs     *cache.TTL[string, struct{}] // the document this process holds a copy of
	fetching singleflight.Group           // one fetch per document, however many ask
	client   *http.Client
}

// NewJWKSCache creates a new JWKS cache with the given TTL.
// Up to 256 key entries are cached (ample for multi-provider JWKS).
func NewJWKSCache(ttl time.Duration) *JWKSCache {
	return &JWKSCache{
		keys: cache.NewTTL[string, *JWK](256, ttl),
		docs: cache.NewTTL[string, struct{}](16, ttl),
		client: &http.Client{
			Timeout: 10 * time.Second,
		},
	}
}

// FetchKey retrieves a JWK by kid from the JWKS endpoint, using the cache.
//
// The document is what is cached, not the key, so a kid the issuer does not
// publish is answered from the copy already held. The kid arrives on an
// unverified token — it is chosen by whoever sent it — so a key lookup must
// not be a way to ask this process to make a request.
//
// Concurrent lookups that do need the document share one fetch: the key rolls
// over for every caller at once, so without this a rotation is a burst.
func (c *JWKSCache) FetchKey(ctx context.Context, jwksURL, kid string) (*JWK, error) {
	if key, ok := c.keys.Get(jwksURL + "#" + kid); ok {
		return key, nil
	}
	if _, fresh := c.docs.Get(jwksURL); fresh {
		return nil, fmt.Errorf("jwks: key with kid %q not found at %s", kid, jwksURL)
	}

	keys, err, _ := c.fetching.Do(jwksURL, func() (any, error) {
		return c.fetchFromRemote(ctx, jwksURL)
	})
	if err != nil {
		return nil, err
	}

	for _, key := range keys.([]*JWK) {
		c.keys.Put(jwksURL+"#"+key.Kid, key)
	}
	c.docs.Put(jwksURL, struct{}{})

	for _, key := range keys.([]*JWK) {
		if key.Kid == kid {
			return key, nil
		}
	}
	return nil, fmt.Errorf("jwks: key with kid %q not found at %s", kid, jwksURL)
}

func (c *JWKSCache) fetchFromRemote(ctx context.Context, jwksURL string) ([]*JWK, error) {
	targetURL := jwksURL
	hc := c.client
	if zappq.IsZAPEndpoint(jwksURL) {
		resolvedURL, zc, _, _, err := zappq.ResolveHTTP(jwksURL, 10*time.Second, "IAM", true)
		if err != nil {
			return nil, fmt.Errorf("jwks: zap endpoint: %w", err)
		}
		targetURL = resolvedURL
		hc = zc
	}

	req, err := http.NewRequestWithContext(ctx, "GET", targetURL, nil)
	if err != nil {
		return nil, fmt.Errorf("jwks: create request: %w", err)
	}

	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("jwks: fetch failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return nil, fmt.Errorf("jwks: read body: %w", err)
	}

	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("jwks: %s returned %d: %s", jwksURL, resp.StatusCode, string(body))
	}

	var jwks struct {
		Keys []*JWK `json:"keys"`
	}
	if err := json.Unmarshal(body, &jwks); err != nil {
		return nil, fmt.Errorf("jwks: decode: %w", err)
	}

	return jwks.Keys, nil
}

// ParseJWTWithJWKS validates a JWT against a JWKS endpoint and returns
// the verified claims.
//
// By default, ParseJWTWithJWKS enforces pure post-quantum ML-DSA-65 ("MLDSA65")
// signatures ONLY and rejects classical RSA/ECDSA tokens fail-closed. Callers
// that require classical RS256/RS384/RS512/ES256/ES384/ES512 compatibility
// during an explicit migration window may opt in with [WithLegacyClassicalCrypto].
//
// The jwksCache parameter is optional; pass nil to skip caching (not recommended).
func ParseJWTWithJWKS(ctx context.Context, token string, jwksURL string, jwksCache *JWKSCache, opts ...JWKSVerifyOption) (jwt.MapClaims, error) {
	if token == "" {
		return nil, errors.New("empty token")
	}
	if jwksURL == "" {
		return nil, errors.New("empty JWKS URL")
	}

	var cfg jwksVerifyConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	// Parse unverified to extract kid and alg from header.
	parser := &jwt.Parser{}
	unverified, _, err := parser.ParseUnverified(token, jwt.MapClaims{})
	if err != nil {
		return nil, fmt.Errorf("jwks: parse unverified: %w", err)
	}

	alg, _ := unverified.Header["alg"].(string)
	if !cfg.allowLegacyClassical && alg != AlgMLDSA65 {
		return nil, fmt.Errorf("jwks: algorithm %q rejected (pure-PQ %s required by default)", alg, AlgMLDSA65)
	}

	kid, _ := unverified.Header["kid"].(string)
	if kid == "" {
		return nil, errors.New("jwks: missing kid in token header")
	}

	// A caller that brings no cache gets one for this call, so the document is
	// still read once and an unpublished kid still costs nothing.
	if jwksCache == nil {
		jwksCache = NewJWKSCache(10 * time.Minute)
	}
	key, err := jwksCache.FetchKey(ctx, jwksURL, kid)
	if err != nil {
		return nil, err
	}

	// Determine allowed methods based on PQ policy and JWK key type.
	var allowedMethods []string
	switch key.Kty {
	case "MLDSA":
		allowedMethods = []string{AlgMLDSA65}
	case "RSA":
		if !cfg.allowLegacyClassical {
			return nil, fmt.Errorf("jwks: classical RSA key %q rejected (pure-PQ %s required by default)", kid, AlgMLDSA65)
		}
		allowedMethods = []string{"RS256", "RS384", "RS512"}
	case "EC":
		if !cfg.allowLegacyClassical {
			return nil, fmt.Errorf("jwks: classical EC key %q rejected (pure-PQ %s required by default)", kid, AlgMLDSA65)
		}
		allowedMethods = []string{"ES256", "ES384", "ES512"}
	default:
		return nil, fmt.Errorf("jwks: unsupported key type %q", key.Kty)
	}

	if key.Alg != "" {
		if !slices.Contains(allowedMethods, key.Alg) {
			return nil, fmt.Errorf("jwks: key %q alg %q not permitted for key type %q", kid, key.Alg, key.Kty)
		}
		allowedMethods = []string{key.Alg}
	}

	pubKey, err := key.VerifyKey()
	if err != nil {
		return nil, fmt.Errorf("jwks: reconstruct public key: %w", err)
	}

	// Parse and verify the token.
	verifyParser := jwt.NewParser(jwt.WithValidMethods(allowedMethods))
	parsedToken, err := verifyParser.Parse(token, func(t *jwt.Token) (any, error) {
		return pubKey, nil
	})
	if err != nil {
		return nil, fmt.Errorf("jwks: verify token: %w", err)
	}

	claims, ok := parsedToken.Claims.(jwt.MapClaims)
	if !ok || !parsedToken.Valid {
		return nil, errors.New("jwks: invalid token claims")
	}

	return claims, nil
}
