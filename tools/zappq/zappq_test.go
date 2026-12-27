// Copyright (c) 2026 Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package zappq

import (
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	"zap-proto.io/go/transport"
	zaphttp "zap-proto.io/http"
)

func genPurePQBundle(t *testing.T) (dir string, serverTLS *tls.Config) {
	t.Helper()
	dir = t.TempDir()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("gen CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "zappq-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	if err := os.WriteFile(filepath.Join(dir, "ca.crt"), caPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	issue := func(cn string, isServer bool) tls.Certificate {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(time.Now().UnixNano()),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			DNSNames:     []string{"localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		if isServer {
			tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		} else {
			tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, k.Public(), caKey)
		if err != nil {
			t.Fatal(err)
		}
		cPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		kDER, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			t.Fatal(err)
		}
		kPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kDER})
		if !isServer {
			if err := os.WriteFile(filepath.Join(dir, "tls.crt"), cPEM, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "tls.key"), kPEM, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		pair, err := tls.X509KeyPair(cPEM, kPEM)
		if err != nil {
			t.Fatal(err)
		}
		return pair
	}

	srvCert := issue("zappq-server", true)
	_ = issue("zappq-client", false)

	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	serverTLS = transport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	})
	return dir, serverTLS
}

func TestResolveHTTPPurePQRoundTripAndFailClosed(t *testing.T) {
	// Plaintext zap:// and zap+tls:// must fail closed when strictPQ is true.
	for _, bad := range []string{"zap://127.0.0.1:9999", "zap+tls://127.0.0.1:9999"} {
		_, client, _, _, err := ResolveHTTP(bad, time.Second, "TEST", true)
		if !errors.Is(err, transport.ErrPurePQRequired) {
			t.Fatalf("ResolveHTTP(%q): err=%v, want ErrPurePQRequired", bad, err)
		}
		req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:9999/ping", nil)
		if _, rerr := client.Do(req); !errors.Is(rerr, transport.ErrPurePQRequired) {
			t.Fatalf("ErrorTransport(%q): err=%v, want ErrPurePQRequired", bad, rerr)
		}
	}

	// Missing Pure-PQ certs must fail closed on zap+pq://.
	t.Setenv("HANZO_PQ_TLS_DIR", "")
	t.Setenv("HANZO_ZAP_TLS_CERT", "")
	t.Setenv("HANZO_ZAP_TLS_KEY", "")
	t.Setenv("HANZO_ZAP_TLS_CA", "")
	baseURL, client, isZAP, purePQ, err := ResolveHTTP("zap+pq://127.0.0.1:9999/v1/health", time.Second, "TEST", true)
	if err != nil {
		t.Fatalf("ResolveHTTP(zap+pq://): unexpected build error: %v", err)
	}
	if !isZAP || !purePQ || baseURL != "http://127.0.0.1:9999/v1/health" {
		t.Fatalf("got (%q, zap=%v, pq=%v)", baseURL, isZAP, purePQ)
	}
	req, _ := http.NewRequest(http.MethodGet, baseURL, nil)
	if _, err := client.Do(req); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("missing certs: err=%v, want ErrPurePQRequired", err)
	}

	// Full Pure-PQ mTLS 1.3 round-trip over zap+pq:// with path suffix.
	dir, serverTLS := genPurePQBundle(t)
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pqLn := tls.NewListener(rawLn, serverTLS)
	srv := &zaphttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		ctx.SetStatusCode(http.StatusOK)
		ctx.SetBodyString("ok:" + string(ctx.Path()))
	}}
	go func() { _ = srv.Serve(pqLn) }()
	t.Cleanup(func() { _ = pqLn.Close() })

	t.Setenv("HANZO_PQ_TLS_DIR", dir)
	t.Setenv("HANZO_ZAP_TLS_SERVER_NAME", "localhost")
	baseURL, client, _, _, err = ResolveHTTP("zap+pq://"+rawLn.Addr().String()+"/v1/ping", 5*time.Second, "TEST", true)
	if err != nil {
		t.Fatalf("ResolveHTTP: %v", err)
	}
	req, _ = http.NewRequest(http.MethodGet, baseURL, nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do(zap+pq://): %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "ok:/v1/ping" {
		t.Fatalf("got %d %q, want 200 ok:/v1/ping", resp.StatusCode, string(body))
	}
}
