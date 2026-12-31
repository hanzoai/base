// Copyright (c) 2026 Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package zappq

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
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
	"strings"
	"sync"
	"testing"
	"time"

	"zap-proto.io/go/transport"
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
	serverTLS = HardenPurePQTLS(&tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	})
	return dir, serverTLS
}

func TestResolveHTTPPurePQRoundTripAndFailClosed(t *testing.T) {
	// Non-Pure-PQ zap+tls:// must always fail closed.
	for _, strict := range []bool{false, true} {
		_, client, _, _, err := ResolveHTTP("zap+tls://127.0.0.1:9999", time.Second, "TEST", strict)
		if !errors.Is(err, transport.ErrPurePQRequired) {
			t.Fatalf("ResolveHTTP(zap+tls://, strict=%v): err=%v, want ErrPurePQRequired", strict, err)
		}
		req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:9999/ping", nil)
		if _, rerr := client.Do(req); !errors.Is(rerr, transport.ErrPurePQRequired) {
			t.Fatalf("ErrorTransport(zap+tls://): err=%v, want ErrPurePQRequired", rerr)
		}
	}

	// Legacy ZAP-HTTP/1.0 schemes must always fail closed with ErrZapHTTPForbidden.
	for _, legacy := range []string{"zap-http://127.0.0.1:9999", "zap+http://127.0.0.1:9999", "zaphttp://127.0.0.1:9999"} {
		_, client, _, _, err := ResolveHTTP(legacy, time.Second, "TEST", false)
		if !errors.Is(err, ErrZapHTTPForbidden) {
			t.Fatalf("ResolveHTTP(%q): err=%v, want ErrZapHTTPForbidden", legacy, err)
		}
		req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:9999/ping", nil)
		if _, rerr := client.Do(req); !errors.Is(rerr, ErrZapHTTPForbidden) {
			t.Fatalf("ErrorTransport(%q): err=%v, want ErrZapHTTPForbidden", legacy, rerr)
		}
	}

	// zap:// (canonical) and fleet-cutover aliases must unconditionally select
	// Pure-PQ (even with strictPQ=false) and fail closed without Pure-PQ certs.
	t.Setenv("HANZO_PQ_TLS_DIR", "")
	t.Setenv("HANZO_ZAP_TLS_CERT", "")
	t.Setenv("HANZO_ZAP_TLS_KEY", "")
	t.Setenv("HANZO_ZAP_TLS_CA", "")
	for _, scheme := range []string{SchemeZAP, SchemePQ, SchemePurePQ, SchemeNativePQ} {
		ep := scheme + "127.0.0.1:9999/v1/health"
		if !IsPurePQEndpoint(ep) {
			t.Fatalf("IsPurePQEndpoint(%q) = false, want true", ep)
		}
		baseURL, client, isZAP, purePQ, err := ResolveHTTP(ep, time.Second, "TEST", false)
		if err != nil {
			t.Fatalf("ResolveHTTP(%q): unexpected build error: %v", ep, err)
		}
		if !isZAP || !purePQ || baseURL != "http://127.0.0.1:9999/v1/health" {
			t.Fatalf("%q: got (%q, zap=%v, pq=%v)", ep, baseURL, isZAP, purePQ)
		}
		req, _ := http.NewRequest(http.MethodGet, baseURL, nil)
		if _, err := client.Do(req); !errors.Is(err, transport.ErrPurePQRequired) {
			t.Fatalf("%q without certs: err=%v, want ErrPurePQRequired", ep, err)
		}
	}

	// Only explicit unix:// (or bare socket path) selects local IPC (purePQ=false).
	uAddr, uSuffix, uPQ, uErr := ParseAddr("unix:///run/hanzo/base.sock", true)
	if uErr != nil || uAddr != "/run/hanzo/base.sock" || uSuffix != "" || uPQ {
		t.Fatalf("ParseAddr(unix://): got (%q, %q, pq=%v, err=%v)", uAddr, uSuffix, uPQ, uErr)
	}

	// Full Pure Native Binary PQ ZAP (0x82/0x83/0x84, NextProtos nil) round-trip.
	dir, serverTLS := genPurePQBundle(t)

	var (
		mu             sync.Mutex
		seenALPN       []string
		seenNegProto   string
		seenTLSVersion uint16
		seenCurveID    tls.CurveID
		seenHost       string
	)
	baseGetCfg := serverTLS.GetConfigForClient
	serverTLS.GetConfigForClient = func(chi *tls.ClientHelloInfo) (*tls.Config, error) {
		mu.Lock()
		seenALPN = append([]string(nil), chi.SupportedProtos...)
		mu.Unlock()
		if baseGetCfg != nil {
			return baseGetCfg(chi)
		}
		return nil, nil
	}

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pqLn := tls.NewListener(rawLn, serverTLS)
	t.Cleanup(func() { _ = pqLn.Close() })

	go func() {
		for {
			c, aerr := pqLn.Accept()
			if aerr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				tc := conn.(*tls.Conn)
				if err := tc.Handshake(); err != nil {
					return
				}
				st := tc.ConnectionState()
				mu.Lock()
				seenNegProto = st.NegotiatedProtocol
				seenTLSVersion = st.Version
				seenCurveID = st.CurveID
				mu.Unlock()

				br := bufio.NewReader(tc)
				raw, rerr := ReadFrame(br)
				if rerr != nil {
					return
				}
				opID, _, streamID, hdrs, _, derr := DecodeOpRequest(raw)
				if derr != nil {
					return
				}
				for _, kv := range hdrs {
					if strings.EqualFold(kv.Key, "Host") {
						mu.Lock()
						seenHost = kv.Value
						mu.Unlock()
					}
				}
				_, uri, _ := strings.Cut(opID, " ")
				if uri == "/v1/stream" {
					_ = WriteFrame(tc, EncodeOpResponse(http.StatusOK, EdgeFlagStreaming, []HeaderPair{
						{Key: "Content-Type", Value: "text/event-stream"},
					}, nil))
					_ = WriteFrame(tc, EncodeStreamFrame(streamID, 1, StreamFlagData|StreamFlagSSE, []byte("chunk-1:")))
					_ = WriteFrame(tc, EncodeStreamFrame(streamID, 2, StreamFlagData|StreamFlagSSE, []byte("chunk-2")))
					_ = WriteFrame(tc, EncodeStreamFrame(streamID, 3, StreamFlagEnd, nil))
					return
				}
				_ = WriteFrame(tc, EncodeOpResponse(http.StatusOK, 0, []HeaderPair{
					{Key: "Content-Type", Value: "text/plain"},
				}, []byte("ok:"+uri)))
			}(c)
		}
	}()

	t.Setenv("HANZO_PQ_TLS_DIR", dir)
	t.Setenv("HANZO_ZAP_TLS_SERVER_NAME", "localhost")

	// Verify client LoadTLSConfig pins MinVersion=MaxVersion=TLS1.3, MLKEM1024, NextProtos=nil.
	cliTLS, err := LoadTLSConfig(rawLn.Addr().String(), nil, false, "TEST")
	if err != nil {
		t.Fatalf("LoadTLSConfig: %v", err)
	}
	if cliTLS.MinVersion != tls.VersionTLS13 || cliTLS.MaxVersion != tls.VersionTLS13 {
		t.Fatalf("TLS version bounds = [0x%x, 0x%x], want TLS 1.3 only", cliTLS.MinVersion, cliTLS.MaxVersion)
	}
	if len(cliTLS.CurvePreferences) != 1 || cliTLS.CurvePreferences[0] != tls.MLKEM1024 {
		t.Fatalf("CurvePreferences = %v, want [MLKEM1024]", cliTLS.CurvePreferences)
	}
	if cliTLS.NextProtos != nil {
		t.Fatalf("NextProtos = %v, want nil", cliTLS.NextProtos)
	}

	// Unary 0x82/0x83 with explicit Host preservation over canonical zap:// and cutover alias zap+native+pq://.
	for _, scheme := range []string{SchemeZAP, SchemeNativePQ} {
		baseURL, client, _, purePQ, err := ResolveHTTP(scheme+rawLn.Addr().String()+"/v1/ping", 5*time.Second, "TEST", false)
		if err != nil {
			t.Fatalf("ResolveHTTP(%s): %v", scheme, err)
		}
		if !purePQ {
			t.Fatalf("ResolveHTTP(%s): purePQ=false, want true", scheme)
		}
		req, _ := http.NewRequest(http.MethodGet, baseURL, nil)
		req.Host = "internal.hanzo.zt"
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("Do(%s): %v", scheme, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "ok:/v1/ping" {
			t.Fatalf("%s: got %d %q, want 200 ok:/v1/ping", scheme, resp.StatusCode, string(body))
		}

		mu.Lock()
		if len(seenALPN) != 0 || seenNegProto != "" {
			t.Fatalf("%s: ALPN = %v / negotiated=%q, want empty (NextProtos: nil)", scheme, seenALPN, seenNegProto)
		}
		if seenTLSVersion != tls.VersionTLS13 || seenCurveID != tls.MLKEM1024 {
			t.Fatalf("%s: TLS state = (0x%x, %v), want (TLS 1.3, MLKEM1024)", scheme, seenTLSVersion, seenCurveID)
		}
		if seenHost != "internal.hanzo.zt" {
			t.Fatalf("%s: Host header on wire = %q, want internal.hanzo.zt", scheme, seenHost)
		}
		mu.Unlock()
	}

	// Streaming 0x84 StreamFrame round-trip.
	streamURL, streamClient, _, _, err := ResolveHTTP("zap+pq://"+rawLn.Addr().String(), 5*time.Second, "TEST", true)
	if err != nil {
		t.Fatalf("ResolveHTTP(stream): %v", err)
	}
	sreq, _ := http.NewRequest(http.MethodGet, streamURL+"/v1/stream", nil)
	sreq.Header.Set("Accept", "text/event-stream")
	sresp, err := streamClient.Do(sreq)
	if err != nil {
		t.Fatalf("Do(stream): %v", err)
	}
	sbody, err := io.ReadAll(sresp.Body)
	sresp.Body.Close()
	if err != nil {
		t.Fatalf("ReadAll(stream): %v", err)
	}
	if string(sbody) != "chunk-1:chunk-2" {
		t.Fatalf("stream body = %q, want chunk-1:chunk-2", string(sbody))
	}
}

func TestLoadTLSConfigRejectsClassicalP256Cert(t *testing.T) {
	dir := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "p256-bad"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	kPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kDER})
	_ = os.WriteFile(filepath.Join(dir, "ca.crt"), cPEM, 0o600)
	_ = os.WriteFile(filepath.Join(dir, "tls.crt"), cPEM, 0o600)
	_ = os.WriteFile(filepath.Join(dir, "tls.key"), kPEM, 0o600)

	t.Setenv("HANZO_PQ_TLS_DIR", dir)
	if _, err := LoadTLSConfig("127.0.0.1:9653", nil, false, "TEST"); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("LoadTLSConfig(P-256): err=%v, want ErrPurePQRequired", err)
	}
}

func TestParseAddrDefaultPort(t *testing.T) {
	if DefaultPort != "9999" {
		t.Fatalf("DefaultPort = %q, want 9999", DefaultPort)
	}

	cases := []struct {
		raw        string
		strictPQ   bool
		wantAddr   string
		wantSuffix string
		wantPQ     bool
	}{
		{"zap://cloud.zt", false, "cloud.zt:9999", "", true},
		{"zap://cloud.zt/v1/health", false, "cloud.zt:9999", "/v1/health", true},
		{"zap+pq://cloud.zt", false, "cloud.zt:9999", "", true},
		{"zap+purepq://cloud.zt", false, "cloud.zt:9999", "", true},
		{"zap+native+pq://cloud.zt", false, "cloud.zt:9999", "", true},
		{"zap://[::1]", false, "[::1]:9999", "", true},
		{"zap://cloud.zt:9653", false, "cloud.zt:9653", "", true},
		{"zap://cloud.zt:9653/v1/health", false, "cloud.zt:9653", "/v1/health", true},
		{"zap+pq://cloud.zt:9653", false, "cloud.zt:9653", "", true},
		{"zap://[::1]:9653", false, "[::1]:9653", "", true},
		{"unix:///run/hanzo/base.sock", true, "/run/hanzo/base.sock", "", false},
		{"/run/hanzo/base.sock", false, "/run/hanzo/base.sock", "", false},
	}

	for _, tc := range cases {
		addr, suffix, pq, err := ParseAddr(tc.raw, tc.strictPQ)
		if err != nil {
			t.Fatalf("ParseAddr(%q): unexpected err: %v", tc.raw, err)
		}
		if addr != tc.wantAddr || suffix != tc.wantSuffix || pq != tc.wantPQ {
			t.Errorf("ParseAddr(%q) = (%q, %q, pq=%v), want (%q, %q, pq=%v)",
				tc.raw, addr, suffix, pq, tc.wantAddr, tc.wantSuffix, tc.wantPQ)
		}
	}

	baseDefault, _, isZAP, pq, err := ResolveHTTP("zap://cloud.zt", time.Second, "TEST", false)
	if err != nil || !isZAP || !pq || baseDefault != "http://cloud.zt:9999" {
		t.Fatalf("ResolveHTTP(zap://cloud.zt) = (%q, zap=%v, pq=%v, err=%v), want http://cloud.zt:9999",
			baseDefault, isZAP, pq, err)
	}
	baseExplicit, _, isZAP, pq, err := ResolveHTTP("zap://cloud.zt:9653", time.Second, "TEST", false)
	if err != nil || !isZAP || !pq || baseExplicit != "http://cloud.zt:9653" {
		t.Fatalf("ResolveHTTP(zap://cloud.zt:9653) = (%q, zap=%v, pq=%v, err=%v), want http://cloud.zt:9653",
			baseExplicit, isZAP, pq, err)
	}
}
