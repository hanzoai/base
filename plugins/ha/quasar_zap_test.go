// Copyright (c) 2026 Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package ha

import (
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"testing"
	"time"

	"zap-proto.io/go/transport"
)

func makeTestHAPQTLS(t *testing.T) (serverTLS, clientTLS *tls.Config) {
	t.Helper()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "base-ha-zap-ca"},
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
	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	signLeaf := func(serial int64, cn string, usage x509.ExtKeyUsage) tls.Certificate {
		key, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("mldsa.GenerateKey(%s): %v", cn, err)
		}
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
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, key.Public(), caKey)
		if err != nil {
			t.Fatalf("CreateCertificate(%s): %v", cn, err)
		}
		pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatalf("MarshalPKCS8PrivateKey(%s): %v", cn, err)
		}
		pair, err := tls.X509KeyPair(
			pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}),
		)
		if err != nil {
			t.Fatalf("X509KeyPair(%s): %v", cn, err)
		}
		return pair
	}

	srvPair := signLeaf(2, "ha-peer-server", x509.ExtKeyUsageServerAuth)
	cliPair := signLeaf(3, "ha-peer-client", x509.ExtKeyUsageClientAuth)

	serverTLS = &tls.Config{
		Certificates: []tls.Certificate{srvPair},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}
	clientTLS = &tls.Config{
		Certificates: []tls.Certificate{cliPair},
		RootCAs:      pool,
		ServerName:   "localhost",
	}
	return serverTLS, clientTLS
}

func TestQuasarWriter_PurePQZAPBinaryHeartbeatAgreementAndFailover(t *testing.T) {
	srvTLS, cliTLS := makeTestHAPQTLS(t)

	w1, err := NewQuasarWriter(QuasarConfig{
		NodeID:            "node-a",
		LocalTarget:       "http://node-a.internal:8090",
		ZAPTLSConfig:      cliTLS,
		HeartbeatInterval: 25 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewQuasarWriter(1): %v", err)
	}
	srv1, err := w1.ListenZAP("127.0.0.1:0", srvTLS)
	if err != nil {
		t.Fatalf("ListenZAP(1): %v", err)
	}
	defer w1.Close()

	w2, err := NewQuasarWriter(QuasarConfig{
		NodeID:            "node-b",
		LocalTarget:       "http://node-b.internal:8090",
		ZAPTLSConfig:      cliTLS,
		HeartbeatInterval: 25 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewQuasarWriter(2): %v", err)
	}
	srv2, err := w2.ListenZAP("127.0.0.1:0", srvTLS)
	if err != nil {
		t.Fatalf("ListenZAP(2): %v", err)
	}
	defer w2.Close()

	w1.cfg.Peers = []string{"zap+pq://" + srv2.Addr().String()}
	w2.cfg.Peers = []string{"zap+pq://" + srv1.Addr().String()}

	if !waitFor(func() bool { return len(w1.members()) == 2 && len(w2.members()) == 2 }, 2*time.Second) {
		t.Fatalf("Pure-PQ ZAP peers failed to converge: w1=%d w2=%d", len(w1.members()), len(w2.members()))
	}

	for _, key := range []string{"", "acme", "org/apps/a/projects/p"} {
		if w1.RedirectTarget(key) != w2.RedirectTarget(key) {
			t.Fatalf("key %q: owners disagree w1=%q w2=%q", key, w1.RedirectTarget(key), w2.RedirectTarget(key))
		}
		if w1.IsWriter(key) == w2.IsWriter(key) {
			t.Fatalf("key %q: expected single writer", key)
		}
	}

	// Plaintext zap:// and non-Pure-PQ zap+tls:// must fail closed.
	for _, bad := range []string{"zap://127.0.0.1:9999", "zap+tls://127.0.0.1:9999"} {
		if _, err := parseZAPPeerAddr(bad); !errors.Is(err, transport.ErrPurePQRequired) {
			t.Fatalf("parseZAPPeerAddr(%q) = %v, want ErrPurePQRequired", bad, err)
		}
	}
}
