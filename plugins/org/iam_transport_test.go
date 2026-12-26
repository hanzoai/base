package org

import (
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	"zap-proto.io/go/transport"
	zaphttp "zap-proto.io/http"
	"zap-proto.io/zip"
)

// serveIAM stands up a zip app on a unix socket with no scheme, which is ZAP —
// the same wire Hanzo IAM's own `serve --zap` listens on. It answers the two
// routes IAMClient reads, and records the Authorization header it saw so a test
// can prove the credential crossed the wire rather than merely that bytes did.
func serveIAM(t *testing.T) (addr string, seen *string) {
	t.Helper()

	var got string
	app := zip.New(zip.Config{AppName: "iam-fake", DisableStartupMessage: true})
	app.Raw(http.MethodGet, "/v1/iam/oauth/userinfo", func(c *zip.Ctx) error {
		got = c.Header("Authorization")
		return c.JSON(200, map[string]any{
			"id":     "u-1",
			"email":  "alice@hanzo.ai",
			"name":   "alice",
			"orgIds": []string{"hanzo"},
		})
	})
	app.Raw(http.MethodGet, "/v1/iam/keys/principal", func(c *zip.Ctx) error {
		if c.Query("accessKey") != "sk-probe" {
			return c.JSON(400, map[string]string{"status": "error", "msg": "the entity does not exist"})
		}
		return c.JSON(200, map[string]any{
			"status": "ok",
			"data": map[string]any{
				"name": "svc", "email": "svc@hanzo.ai", "owner": "hanzo", "isAdmin": false,
			},
		})
	})

	// A socket rather than a port: no allocation race, nothing left listening on
	// a shared address if a test fails.
	addr = filepath.Join(t.TempDir(), "iam.sock")
	if _, err := zip.Serve(app, addr); err != nil {
		t.Fatalf("serve: %v", err)
	}
	t.Cleanup(func() { _ = app.Shutdown() })

	// Serve returns once the listeners are STARTING; the socket appears a moment
	// later. Wait for the address to exist rather than race it.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(addr); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("zap listener never bound %s", addr)
		}
		time.Sleep(2 * time.Millisecond)
	}

	return addr, &got
}

// A bare address selects ZAP, and every read IAMClient makes crosses it intact.
func TestIAMClientOverZAP(t *testing.T) {
	addr, seen := serveIAM(t)

	c := NewIAMClient(addr)

	user, err := c.ValidateToken("tok-abc")
	if err != nil {
		t.Fatalf("ValidateToken over zap: %v", err)
	}
	if user.ID != "u-1" || user.Email != "alice@hanzo.ai" {
		t.Fatalf("decoded %+v", user)
	}
	if *seen != "Bearer tok-abc" {
		t.Fatalf("authorization did not cross the wire: %q", *seen)
	}

	c.SetAdminCreds(AdminCreds{ClientID: "svc", ClientSecret: "shh", Owner: "hanzo"})
	key, err := c.ResolveAPIKey("sk-probe")
	if err != nil {
		t.Fatalf("ResolveAPIKey over zap: %v", err)
	}
	if key.ID != "hanzo/svc" || len(key.OrgIDs) != 1 || key.OrgIDs[0] != "hanzo" {
		t.Fatalf("decoded %+v", key)
	}
}

// The endpoint's scheme is the only thing that selects the wire, and an http
// endpoint keeps net/http exactly as before.
func TestResolveIAMSelectsWireByScheme(t *testing.T) {
	for _, tc := range []struct {
		endpoint string
		wantURL  string
		wantZAP  bool
		wantPQ   bool
	}{
		{"", "https://hanzo.id", false, false},
		{"https://hanzo.id/", "https://hanzo.id", false, false},
		{"http://iam.hanzo.svc:8000", "http://iam.hanzo.svc:8000", false, false},
		{"iam.hanzo.svc:9653", "http://iam.hanzo.svc:9653", true, false},
		{"zap://iam.hanzo.svc:9653", "http://iam.hanzo.svc:9653", true, false},
		{"zap+pq://iam.hanzo.svc:9653", "http://iam.hanzo.svc:9653", true, true},
		{"zap+purepq://iam.hanzo.svc:9653", "http://iam.hanzo.svc:9653", true, true},
		{"/run/hanzo/iam.sock", "http://iam", true, false},
	} {
		url, client := resolveIAM(tc.endpoint, 0)
		if url != tc.wantURL {
			t.Errorf("%q -> url %q, want %q", tc.endpoint, url, tc.wantURL)
		}
		zt, isZAP := client.Transport.(*zapTransport)
		if isZAP != tc.wantZAP {
			t.Errorf("%q -> zap %v, want %v", tc.endpoint, isZAP, tc.wantZAP)
		}
		if isZAP && zt.purePQ != tc.wantPQ {
			t.Errorf("%q -> purePQ %v, want %v", tc.endpoint, zt.purePQ, tc.wantPQ)
		}
	}
}

func TestIAMClientOverPurePQZAP(t *testing.T) {
	dir := t.TempDir()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "iam-pq-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("CreateCertificate(CA): %v", err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	caFile := filepath.Join(dir, "ca.crt")
	_ = os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600)
	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	signLeaf := func(serial int64, cn string, usage x509.ExtKeyUsage) ([]byte, []byte, tls.Certificate) {
		key, _ := mldsa.GenerateKey(mldsa.MLDSA65())
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{usage},
			DNSNames:     []string{"localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, _ := x509.CreateCertificate(rand.Reader, tmpl, caCert, key.Public(), caKey)
		pkcs8, _ := x509.MarshalPKCS8PrivateKey(key)
		cPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		kPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
		pair, _ := tls.X509KeyPair(cPEM, kPEM)
		return cPEM, kPEM, pair
	}

	_, _, srvPair := signLeaf(2, "iam-srv", x509.ExtKeyUsageServerAuth)
	cliCert, cliKey, _ := signLeaf(3, "base-cli", x509.ExtKeyUsageClientAuth)
	certFile := filepath.Join(dir, "tls.crt")
	keyFile := filepath.Join(dir, "tls.key")
	_ = os.WriteFile(certFile, cliCert, 0o600)
	_ = os.WriteFile(keyFile, cliKey, 0o600)

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srvTLS := transport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{srvPair},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	})
	pqLn := tls.NewListener(rawLn, srvTLS)
	srv := &zaphttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		ctx.SetStatusCode(200)
		ctx.SetContentType("application/json")
		_, _ = ctx.WriteString(`{"id":"u-pq","email":"pq@hanzo.ai","name":"pq","orgIds":["hanzo"]}`)
	}}
	go func() { _ = srv.Serve(pqLn) }()
	t.Cleanup(func() { _ = pqLn.Close() })

	t.Setenv("IAM_ZAP_TLS_CERT", certFile)
	t.Setenv("IAM_ZAP_TLS_KEY", keyFile)
	t.Setenv("IAM_ZAP_TLS_CA", caFile)
	t.Setenv("IAM_ZAP_TLS_SERVER_NAME", "localhost")

	user, err := ValidateIAMToken("tok-pq", Config{
		IAMEndpoint: "https://hanzo.id",
		IAMAddress:  "zap+pq://" + rawLn.Addr().String(),
	})
	if err != nil {
		t.Fatalf("ValidateIAMToken(zap+pq://): %v", err)
	}
	if user.ID != "u-pq" || user.Email != "pq@hanzo.ai" {
		t.Fatalf("unexpected user %+v", user)
	}
}

// A token is minted against the brand, whose host decides the issuer, so the
// in-cluster address is refused rather than quietly stamping the wrong brand.
func TestExchangeRefusesClusterAddress(t *testing.T) {
	_, _, err := ExchangeOAuth2Token("code", "https://app/cb", Config{
		IAMEndpoint: "iam.hanzo.svc:9653",
	})
	if err == nil {
		t.Fatal("expected a refusal for a non-http endpoint")
	}
	if !strings.Contains(err.Error(), "brand") {
		t.Fatalf("unhelpful error: %v", err)
	}
}
