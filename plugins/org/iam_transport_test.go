package org

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/base/tools/zappq"
	"zap-proto.io/go/transport"
)

// serveIAM stands up a Pure Native Binary ZAP (0x82/0x83/0x84) listener on a
// unix socket. It answers the two routes IAMClient reads plus a streaming SSE
// route, and records the Authorization and Host headers it saw on the wire.
func serveIAM(t *testing.T) (addr string, seenAuth, seenHost *string) {
	t.Helper()

	var (
		mu   sync.Mutex
		auth string
		host string
	)
	addr = filepath.Join(t.TempDir(), "iam.sock")
	ln, err := net.Listen("unix", addr)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				br := bufio.NewReader(c)
				raw, rerr := zappq.ReadFrame(br)
				if rerr != nil {
					return
				}
				opID, _, streamID, hdrs, _, derr := zappq.DecodeOpRequest(raw)
				if derr != nil {
					return
				}
				_, target, _ := strings.Cut(opID, " ")
				u, _ := url.ParseRequestURI(target)
				var authHdr, hostHdr string
				for _, kv := range hdrs {
					if strings.EqualFold(kv.Key, "Authorization") {
						authHdr = kv.Value
					} else if strings.EqualFold(kv.Key, "Host") {
						hostHdr = kv.Value
					}
				}
				mu.Lock()
				if hostHdr != "" {
					host = hostHdr
				}
				mu.Unlock()

				switch u.Path {
				case "/v1/iam/stream":
					_ = zappq.WriteFrame(c, zappq.EncodeOpResponse(http.StatusOK, zappq.EdgeFlagStreaming, []zappq.HeaderPair{
						{Key: "Content-Type", Value: "text/event-stream"},
					}, []byte("head:")))
					_ = zappq.WriteFrame(c, zappq.EncodeStreamFrame(streamID, 1, zappq.StreamFlagData|zappq.StreamFlagSSE, []byte("part1:")))
					_ = zappq.WriteFrame(c, zappq.EncodeStreamFrame(streamID, 2, zappq.StreamFlagData|zappq.StreamFlagSSE, []byte("part2")))
					_ = zappq.WriteFrame(c, zappq.EncodeStreamFrame(streamID, 3, zappq.StreamFlagEnd, nil))
					return
				case "/v1/iam/stream-cancel":
					_ = zappq.WriteFrame(c, zappq.EncodeOpResponse(http.StatusOK, zappq.EdgeFlagStreaming, nil, nil))
					_ = zappq.WriteFrame(c, zappq.EncodeStreamFrame(streamID, 1, zappq.StreamFlagCancel, nil))
					return
				}

				var status uint32 = http.StatusNotFound
				var body []byte
				switch u.Path {
				case "/v1/iam/oauth/userinfo":
					mu.Lock()
					auth = authHdr
					mu.Unlock()
					status = http.StatusOK
					body, _ = json.Marshal(map[string]any{
						"id":     "u-1",
						"email":  "alice@hanzo.ai",
						"name":   "alice",
						"orgIds": []string{"hanzo"},
					})
				case "/v1/iam/keys/principal":
					if u.Query().Get("accessKey") != "sk-probe" {
						status = http.StatusBadRequest
						body, _ = json.Marshal(map[string]string{"status": "error", "msg": "the entity does not exist"})
					} else {
						status = http.StatusOK
						body, _ = json.Marshal(map[string]any{
							"status": "ok",
							"data": map[string]any{
								"name": "svc", "email": "svc@hanzo.ai", "owner": "hanzo", "isAdmin": false,
							},
						})
					}
				}
				respFrame := zappq.EncodeOpResponse(status, 0, []zappq.HeaderPair{
					{Key: "Content-Type", Value: "application/json"},
				}, body)
				_ = zappq.WriteFrame(c, respFrame)
			}(conn)
		}
	}()

	return addr, &auth, &host
}

// A bare address selects ZAP, and every read IAMClient makes crosses it intact.
func TestIAMClientOverZAP(t *testing.T) {
	addr, seenAuth, seenHost := serveIAM(t)

	c := NewIAMClient(addr)

	user, err := c.ValidateToken("tok-abc")
	if err != nil {
		t.Fatalf("ValidateToken over zap: %v", err)
	}
	if user.ID != "u-1" || user.Email != "alice@hanzo.ai" {
		t.Fatalf("decoded %+v", user)
	}
	if *seenAuth != "Bearer tok-abc" {
		t.Fatalf("authorization did not cross the wire: %q", *seenAuth)
	}
	if *seenHost != "iam" {
		t.Fatalf("Host header did not cross the wire: %q, want iam", *seenHost)
	}

	c.SetAdminCreds(AdminCreds{ClientID: "svc", ClientSecret: "shh", Owner: "hanzo"})
	key, err := c.ResolveAPIKey("sk-probe")
	if err != nil {
		t.Fatalf("ResolveAPIKey over zap: %v", err)
	}
	if key.ID != "hanzo/svc" || len(key.OrgIDs) != 1 || key.OrgIDs[0] != "hanzo" {
		t.Fatalf("decoded %+v", key)
	}

	// Verify 0x84 StreamFrame incremental streaming and custom Host preservation.
	baseURL, hc := resolveIAM(addr, 5*time.Second)
	req, _ := http.NewRequest(http.MethodGet, baseURL+"/v1/iam/stream", nil)
	req.Host = "hanzo.id"
	req.Header.Set("Accept", "text/event-stream")
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("streaming request failed: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read stream body: %v", err)
	}
	if string(body) != "head:part1:part2" {
		t.Fatalf("stream body = %q, want head:part1:part2", string(body))
	}
	if *seenHost != "hanzo.id" {
		t.Fatalf("custom Host header did not cross wire: %q, want hanzo.id", *seenHost)
	}

	// Verify 0x84 StreamFlagCancel surfaces context.Canceled.
	creq, _ := http.NewRequest(http.MethodGet, baseURL+"/v1/iam/stream-cancel", nil)
	cresp, err := hc.Do(creq)
	if err != nil {
		t.Fatalf("stream-cancel request failed: %v", err)
	}
	_, rerr := io.ReadAll(cresp.Body)
	cresp.Body.Close()
	if !errors.Is(rerr, context.Canceled) {
		t.Fatalf("stream-cancel read err = %v, want context.Canceled", rerr)
	}
}

// The endpoint's scheme is the only thing that selects the wire, and an http
// endpoint keeps net/http exactly as before. Legacy zap-http:// fails closed.
func TestResolveIAMSelectsWireByScheme(t *testing.T) {
	for _, tc := range []struct {
		endpoint string
		wantURL  string
		wantAddr string
		wantZAP  bool
		wantPQ   bool
	}{
		{"", "https://hanzo.id", "", false, false},
		{"https://hanzo.id/", "https://hanzo.id", "", false, false},
		{"http://iam.hanzo.svc:8000", "http://iam.hanzo.svc:8000", "", false, false},
		{"iam.hanzo.svc:9653", "http://iam.hanzo.svc:9653", "iam.hanzo.svc:9653", true, false},
		{"zap://cloud.zt", "http://cloud.zt:9999", "cloud.zt:9999", true, true},
		{"zap+pq://cloud.zt", "http://cloud.zt:9999", "cloud.zt:9999", true, true},
		{"zap+purepq://cloud.zt", "http://cloud.zt:9999", "cloud.zt:9999", true, true},
		{"zap+native+pq://cloud.zt", "http://cloud.zt:9999", "cloud.zt:9999", true, true},
		{"zap://cloud.zt:9653", "http://cloud.zt:9653", "cloud.zt:9653", true, true},
		{"zap://iam.hanzo.svc:9653", "http://iam.hanzo.svc:9653", "iam.hanzo.svc:9653", true, true},
		{"zap+pq://iam.hanzo.svc:9653", "http://iam.hanzo.svc:9653", "iam.hanzo.svc:9653", true, true},
		{"zap+purepq://iam.hanzo.svc:9653", "http://iam.hanzo.svc:9653", "iam.hanzo.svc:9653", true, true},
		{"zap+native+pq://iam.hanzo.svc:9653", "http://iam.hanzo.svc:9653", "iam.hanzo.svc:9653", true, true},
		{"unix:///run/hanzo/iam.sock", "http://iam", "/run/hanzo/iam.sock", true, false},
		{"/run/hanzo/iam.sock", "http://iam", "/run/hanzo/iam.sock", true, false},
	} {
		url, client := resolveIAM(tc.endpoint, 0)
		if url != tc.wantURL {
			t.Errorf("%q -> url %q, want %q", tc.endpoint, url, tc.wantURL)
		}
		zt, isZAP := client.Transport.(*zapTransport)
		if isZAP != tc.wantZAP {
			t.Errorf("%q -> zap %v, want %v", tc.endpoint, isZAP, tc.wantZAP)
		}
		if isZAP && zt.addr != tc.wantAddr {
			t.Errorf("%q -> addr %q, want %q", tc.endpoint, zt.addr, tc.wantAddr)
		}
		if isZAP && zt.purePQ != tc.wantPQ {
			t.Errorf("%q -> purePQ %v, want %v", tc.endpoint, zt.purePQ, tc.wantPQ)
		}
	}

	for _, legacy := range []string{
		"zap-http://iam.hanzo.svc:9653",
		"zap+http://iam.hanzo.svc:9653",
		"zaphttp://iam.hanzo.svc:9653",
	} {
		_, forbiddenClient := resolveIAM(legacy, 0)
		if _, err := forbiddenClient.Get("http://forbidden/v1/iam/oauth/userinfo"); !errors.Is(err, ErrZapHTTPForbidden) {
			t.Fatalf("%q err = %v, want ErrZapHTTPForbidden", legacy, err)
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

	var (
		mu             sync.Mutex
		seenALPN       []string
		seenNegProto   string
		seenTLSVersion uint16
		seenCurveID    tls.CurveID
		seenHost       string
		seenOpID       string
	)

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srvTLS := zappq.HardenPurePQTLS(&tls.Config{
		Certificates: []tls.Certificate{srvPair},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	})
	baseGetCfg := srvTLS.GetConfigForClient
	srvTLS.GetConfigForClient = func(chi *tls.ClientHelloInfo) (*tls.Config, error) {
		mu.Lock()
		seenALPN = append([]string(nil), chi.SupportedProtos...)
		mu.Unlock()
		if baseGetCfg != nil {
			return baseGetCfg(chi)
		}
		return nil, nil
	}
	pqLn := tls.NewListener(rawLn, srvTLS)
	t.Cleanup(func() { _ = pqLn.Close() })

	go func() {
		for {
			conn, aerr := pqLn.Accept()
			if aerr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				tc := c.(*tls.Conn)
				if herr := tc.Handshake(); herr != nil {
					return
				}
				st := tc.ConnectionState()
				mu.Lock()
				seenNegProto = st.NegotiatedProtocol
				seenTLSVersion = st.Version
				seenCurveID = st.CurveID
				mu.Unlock()

				br := bufio.NewReader(tc)
				raw, rerr := zappq.ReadFrame(br)
				if rerr != nil {
					return
				}
				opID, _, streamID, hdrs, _, derr := zappq.DecodeOpRequest(raw)
				if derr != nil {
					return
				}
				mu.Lock()
				seenOpID = opID
				for _, kv := range hdrs {
					if strings.EqualFold(kv.Key, "Host") {
						seenHost = kv.Value
					}
				}
				mu.Unlock()

				if strings.HasSuffix(opID, "/v1/iam/events") {
					_ = zappq.WriteFrame(tc, zappq.EncodeOpResponse(http.StatusOK, zappq.EdgeFlagStreaming, []zappq.HeaderPair{
						{Key: "Content-Type", Value: "text/event-stream"},
					}, nil))
					_ = zappq.WriteFrame(tc, zappq.EncodeStreamFrame(streamID, 1, zappq.StreamFlagData|zappq.StreamFlagSSE, []byte("data: ok\n\n")))
					_ = zappq.WriteFrame(tc, zappq.EncodeStreamFrame(streamID, 2, zappq.StreamFlagEnd, nil))
					return
				}

				respFrame := zappq.EncodeOpResponse(http.StatusOK, 0, []zappq.HeaderPair{
					{Key: "Content-Type", Value: "application/json"},
				}, []byte(`{"id":"u-pq","email":"pq@hanzo.ai","name":"pq","orgIds":["hanzo"]}`))
				_ = zappq.WriteFrame(tc, respFrame)
			}(conn)
		}
	}()

	t.Setenv("IAM_ZAP_TLS_CERT", certFile)
	t.Setenv("IAM_ZAP_TLS_KEY", keyFile)
	t.Setenv("IAM_ZAP_TLS_CA", caFile)
	t.Setenv("IAM_ZAP_TLS_SERVER_NAME", "localhost")

	// Verify TLS config invariants: TLS 1.3 only, MLKEM1024 only, NextProtos nil.
	cliTLS, err := loadPurePQIAMTLS(rawLn.Addr().String(), nil, true)
	if err != nil {
		t.Fatalf("loadPurePQIAMTLS: %v", err)
	}
	if cliTLS.MinVersion != tls.VersionTLS13 || cliTLS.MaxVersion != tls.VersionTLS13 {
		t.Fatalf("TLS versions = [0x%x, 0x%x], want TLS 1.3 only", cliTLS.MinVersion, cliTLS.MaxVersion)
	}
	if len(cliTLS.CurvePreferences) != 1 || cliTLS.CurvePreferences[0] != tls.MLKEM1024 {
		t.Fatalf("CurvePreferences = %v, want [MLKEM1024]", cliTLS.CurvePreferences)
	}
	if cliTLS.NextProtos != nil {
		t.Fatalf("NextProtos = %v, want nil", cliTLS.NextProtos)
	}

	for _, scheme := range []string{zappq.SchemeZAP, zappq.SchemePQ} {
		user, err := ValidateIAMToken("tok-pq", Config{
			IAMEndpoint: "https://hanzo.id",
			IAMAddress:  scheme + rawLn.Addr().String(),
		})
		if err != nil {
			t.Fatalf("ValidateIAMToken(%s): %v", scheme, err)
		}
		if user.ID != "u-pq" || user.Email != "pq@hanzo.ai" {
			t.Fatalf("%s: unexpected user %+v", scheme, user)
		}

		mu.Lock()
		if len(seenALPN) != 0 || seenNegProto != "" {
			t.Fatalf("%s: server observed ALPN=%v negotiated=%q, want empty (NextProtos: nil)", scheme, seenALPN, seenNegProto)
		}
		if seenTLSVersion != tls.VersionTLS13 || seenCurveID != tls.MLKEM1024 {
			t.Fatalf("%s: server observed TLS=(0x%x, %v), want (TLS 1.3, MLKEM1024)", scheme, seenTLSVersion, seenCurveID)
		}
		if seenOpID != "GET /v1/iam/oauth/userinfo" {
			t.Fatalf("%s: OpID = %q, want GET /v1/iam/oauth/userinfo", scheme, seenOpID)
		}
		if seenHost != rawLn.Addr().String() {
			t.Fatalf("%s: Host header = %q, want %q", scheme, seenHost, rawLn.Addr().String())
		}
		mu.Unlock()
	}

	// Verify 0x84 streaming over Pure-PQ mTLS 1.3 TCP and custom Host header.
	baseURL, hc := resolveIAM("zap+native+pq://"+rawLn.Addr().String(), 5*time.Second)
	sreq, _ := http.NewRequest(http.MethodGet, baseURL+"/v1/iam/events", nil)
	sreq.Host = "iam.hanzo.zt"
	sreq.Header.Set("Accept", "text/event-stream")
	sresp, err := hc.Do(sreq)
	if err != nil {
		t.Fatalf("streaming Pure-PQ request failed: %v", err)
	}
	sbody, err := io.ReadAll(sresp.Body)
	sresp.Body.Close()
	if err != nil {
		t.Fatalf("read Pure-PQ stream body: %v", err)
	}
	if string(sbody) != "data: ok\n\n" {
		t.Fatalf("Pure-PQ stream body = %q, want %q", string(sbody), "data: ok\n\n")
	}
	mu.Lock()
	if seenHost != "iam.hanzo.zt" {
		t.Fatalf("Host header on Pure-PQ wire = %q, want iam.hanzo.zt", seenHost)
	}
	mu.Unlock()
}

func TestIAMPurePQFailClosedEnforcement(t *testing.T) {
	// 1. Missing Pure-PQ mTLS credentials on zap:// (canonical) and zap+pq:// must fail closed.
	t.Setenv("IAM_ZAP_TLS_CERT", "")
	t.Setenv("IAM_ZAP_TLS_KEY", "")
	t.Setenv("IAM_ZAP_TLS_CA", "")
	t.Setenv("HANZO_ZAP_TLS_CERT", "")
	t.Setenv("HANZO_ZAP_TLS_KEY", "")
	t.Setenv("HANZO_ZAP_TLS_CA", "")
	t.Setenv("ZAP_TLS_CERT", "")
	t.Setenv("ZAP_TLS_KEY", "")
	t.Setenv("ZAP_TLS_CA", "")
	t.Setenv("HANZO_PQ_TLS_DIR", "")
	t.Setenv("ZAP_TLS_DIR", "")

	for _, scheme := range []string{zappq.SchemeZAP, zappq.SchemePQ} {
		baseURL, hc := resolveIAM(scheme+"127.0.0.1:19653", time.Second)
		req, _ := http.NewRequest(http.MethodGet, baseURL+"/v1/iam/oauth/userinfo", nil)
		if _, err := hc.Do(req); !errors.Is(err, transport.ErrPurePQRequired) {
			t.Fatalf("%s without certs: err=%v, want ErrPurePQRequired", scheme, err)
		}
	}

	// 2. Classical (ECDSA P-256) server & certs must be rejected fail-closed.
	dir := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "classical-iam"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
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
	if _, err := loadPurePQIAMTLS("127.0.0.1:9653", nil, true); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("classical P-256 bundle: err=%v, want ErrPurePQRequired", err)
	}

	// 3. Classical server handshake against a Pure-PQ client must fail closed.
	pqDir := t.TempDir()
	caKey, _ := mldsa.GenerateKey(mldsa.MLDSA65())
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(10),
		Subject:               pkix.Name{CommonName: "pq-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, _ := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	caCert, _ := x509.ParseCertificate(caDER)
	cliKey, _ := mldsa.GenerateKey(mldsa.MLDSA65())
	cliTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(11),
		Subject:      pkix.Name{CommonName: "pq-cli"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	cliDER, _ := x509.CreateCertificate(rand.Reader, cliTmpl, caCert, cliKey.Public(), caKey)
	cliKeyDER, _ := x509.MarshalPKCS8PrivateKey(cliKey)
	_ = os.WriteFile(filepath.Join(pqDir, "ca.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600)
	_ = os.WriteFile(filepath.Join(pqDir, "tls.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cliDER}), 0o600)
	_ = os.WriteFile(filepath.Join(pqDir, "tls.key"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: cliKeyDER}), 0o600)

	classicalPair, err := tls.X509KeyPair(cPEM, kPEM)
	if err != nil {
		t.Fatal(err)
	}
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	classicalLn := tls.NewListener(rawLn, &tls.Config{
		Certificates:     []tls.Certificate{classicalPair},
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519},
	})
	t.Cleanup(func() { _ = classicalLn.Close() })
	go func() {
		for {
			c, aerr := classicalLn.Accept()
			if aerr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = conn.(*tls.Conn).Handshake()
			}(c)
		}
	}()

	t.Setenv("HANZO_PQ_TLS_DIR", pqDir)
	t.Setenv("IAM_ZAP_TLS_SERVER_NAME", "localhost")
	for _, scheme := range []string{zappq.SchemeZAP, zappq.SchemePQ} {
		baseURL, hc := resolveIAM(scheme+rawLn.Addr().String(), 2*time.Second)
		req, _ := http.NewRequest(http.MethodGet, baseURL+"/v1/iam/oauth/userinfo", nil)
		if _, err := hc.Do(req); err == nil {
			t.Fatalf("Pure-PQ client (%s) succeeded against classical X25519/P-256 server; expected fail-closed error", scheme)
		}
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
