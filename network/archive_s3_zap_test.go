// Copyright (c) 2026 Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package network

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	objectwire "hanzo.ai/s3/s3/wire/object"
	"zap-proto.io/go/rpc"
	"zap-proto.io/go/transport"
)

type testS3PQTLS struct {
	caFile    string
	certFile  string
	keyFile   string
	serverTLS *tls.Config
	clientTLS *tls.Config
}

func makeTestS3MLDSAPKI(t *testing.T) testS3PQTLS {
	t.Helper()
	dir := t.TempDir()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "base-s3-zap-ca"},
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
	if err := os.WriteFile(caFile, pemEncode("CERTIFICATE", caDER), 0o600); err != nil {
		t.Fatalf("write ca.crt: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	signLeaf := func(serial int64, cn string, usage x509.ExtKeyUsage) ([]byte, []byte, tls.Certificate) {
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
		cPEM := pemEncode("CERTIFICATE", der)
		kPEM := pemEncode("PRIVATE KEY", pkcs8)
		pair, err := tls.X509KeyPair(cPEM, kPEM)
		if err != nil {
			t.Fatalf("X509KeyPair(%s): %v", cn, err)
		}
		return cPEM, kPEM, pair
	}

	_, _, srvPair := signLeaf(2, "s3-server", x509.ExtKeyUsageServerAuth)
	cliCertPEM, cliKeyPEM, cliPair := signLeaf(3, "base-client", x509.ExtKeyUsageClientAuth)
	certFile := filepath.Join(dir, "tls.crt")
	keyFile := filepath.Join(dir, "tls.key")
	_ = os.WriteFile(certFile, cliCertPEM, 0o600)
	_ = os.WriteFile(keyFile, cliKeyPEM, 0o600)

	return testS3PQTLS{
		caFile:   caFile,
		certFile: certFile,
		keyFile:  keyFile,
		serverTLS: transport.PurePQTLSConfig(&tls.Config{
			Certificates: []tls.Certificate{srvPair},
			ClientCAs:    pool,
			ClientAuth:   tls.RequireAndVerifyClientCert,
		}),
		clientTLS: transport.PurePQTLSConfig(&tls.Config{
			Certificates: []tls.Certificate{cliPair},
			RootCAs:      pool,
			ServerName:   "localhost",
		}),
	}
}

func pemEncode(typ string, der []byte) []byte {
	return []byte("-----BEGIN " + typ + "-----\n" + encodeB64(der) + "-----END " + typ + "-----\n")
}

func encodeB64(der []byte) string {
	const alpha = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	var b strings.Builder
	col := 0
	emit := func(ch byte) {
		b.WriteByte(ch)
		col++
		if col == 64 {
			b.WriteByte('\n')
			col = 0
		}
	}
	for i := 0; i < len(der); i += 3 {
		var v uint32
		rem := len(der) - i
		v |= uint32(der[i]) << 16
		if rem > 1 {
			v |= uint32(der[i+1]) << 8
		}
		if rem > 2 {
			v |= uint32(der[i+2])
		}
		emit(alpha[(v>>18)&63])
		emit(alpha[(v>>12)&63])
		if rem > 1 {
			emit(alpha[(v>>6)&63])
		} else {
			emit('=')
		}
		if rem > 2 {
			emit(alpha[v&63])
		} else {
			emit('=')
		}
	}
	if col != 0 {
		b.WriteByte('\n')
	}
	return b.String()
}

type memS3ZAPHandler struct {
	mu      sync.Mutex
	buckets map[string]map[string][]byte
}

func (h *memS3ZAPHandler) BucketExists(_ []byte, req []byte) ([]byte, error) {
	v, err := objectwire.WrapBucketExistsRequest(req)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	_, ok := h.buckets[v.Bucket()]
	h.mu.Unlock()
	return objectwire.NewBucketExistsResponse(objectwire.BucketExistsResponseInput{Exists: ok}), nil
}

func (h *memS3ZAPHandler) PutObject(_ []byte, req []byte) ([]byte, error) {
	v, err := objectwire.WrapPutObjectRequest(req)
	if err != nil {
		return nil, err
	}
	bucket := strings.Clone(v.Bucket())
	key := strings.Clone(v.Key())
	h.mu.Lock()
	b, ok := h.buckets[bucket]
	if !ok {
		h.mu.Unlock()
		return nil, &rpcStatusErr{code: rpc.StatusNotFound, msg: "[S3:NoSuchBucket] missing"}
	}
	b[key] = append([]byte(nil), v.Data()...)
	h.mu.Unlock()
	return objectwire.NewPutObjectResponse(objectwire.PutObjectResponseInput{
		Etag:             "etag-1",
		Size:             int64(len(v.Data())),
		LastModifiedUnix: time.Now().Unix(),
	}), nil
}

func (h *memS3ZAPHandler) GetObject(_ []byte, req []byte) ([]byte, error) {
	v, err := objectwire.WrapGetObjectRequest(req)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	b := h.buckets[v.Bucket()]
	data, ok := b[v.Key()]
	h.mu.Unlock()
	if !ok {
		return nil, &rpcStatusErr{code: rpc.StatusNotFound, msg: "[S3:NoSuchKey] missing"}
	}
	return objectwire.NewGetObjectResponse(objectwire.GetObjectResponseInput{
		Data:        data,
		ContentType: "application/octet-stream",
		Size:        int64(len(data)),
	}), nil
}

func (h *memS3ZAPHandler) ListObjects(_ []byte, req []byte) ([]byte, error) {
	v, err := objectwire.WrapListObjectsRequest(req)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	b := h.buckets[v.Bucket()]
	var keys []string
	for k := range b {
		if strings.HasPrefix(k, v.Prefix()) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	objs := make([]objectwire.ObjectInfoInput, 0, len(keys))
	for _, k := range keys {
		objs = append(objs, objectwire.ObjectInfoInput{Key: k, Size: int64(len(b[k]))})
	}
	h.mu.Unlock()
	return objectwire.NewListObjectsResponse(objectwire.ListObjectsResponseInput{Objects: objs}), nil
}

func (h *memS3ZAPHandler) MakeBucket(_, _ []byte) ([]byte, error)            { return nil, errors.New("unused") }
func (h *memS3ZAPHandler) ListBuckets(_, _ []byte) ([]byte, error)           { return nil, errors.New("unused") }
func (h *memS3ZAPHandler) RemoveBucket(_, _ []byte) ([]byte, error)          { return nil, errors.New("unused") }
func (h *memS3ZAPHandler) StatObject(_, _ []byte) ([]byte, error)            { return nil, errors.New("unused") }
func (h *memS3ZAPHandler) DeleteObject(_, _ []byte) ([]byte, error)          { return nil, errors.New("unused") }
func (h *memS3ZAPHandler) CreateMultipartUpload(_, _ []byte) ([]byte, error) { return nil, errors.New("unused") }
func (h *memS3ZAPHandler) UploadPart(_, _ []byte) ([]byte, error)            { return nil, errors.New("unused") }
func (h *memS3ZAPHandler) CompleteMultipartUpload(_, _ []byte) ([]byte, error) {
	return nil, errors.New("unused")
}
func (h *memS3ZAPHandler) AbortMultipartUpload(_, _ []byte) ([]byte, error) { return nil, errors.New("unused") }
func (h *memS3ZAPHandler) ListParts(_, _ []byte) ([]byte, error)            { return nil, errors.New("unused") }

type rpcStatusErr struct {
	code uint32
	msg  string
}

func (e *rpcStatusErr) Error() string     { return e.msg }
func (e *rpcStatusErr) RPCStatus() uint32 { return e.code }

func TestS3ZAPArchive_PurePQRoundtripAndFailClosed(t *testing.T) {
	pki := makeTestS3MLDSAPKI(t)
	h := &memS3ZAPHandler{buckets: map[string]map[string][]byte{"wal-archive": {}}}

	srv, err := transport.ListenPurePQ("tcp", "127.0.0.1:0", pki.serverTLS, func(env []byte) ([]byte, error) {
		return objectwire.DispatchHanzoS3Object(h, env)
	})
	if err != nil {
		t.Fatalf("ListenPurePQ: %v", err)
	}
	defer srv.Close()

	t.Setenv("S3_ZAP_ENDPOINT", "zap+pq://"+srv.Addr().String())
	t.Setenv("S3_ZAP_TLS_CERT", pki.certFile)
	t.Setenv("S3_ZAP_TLS_KEY", pki.keyFile)
	t.Setenv("S3_ZAP_TLS_CA", pki.caFile)
	t.Setenv("S3_ZAP_TLS_SERVER_NAME", "localhost")
	t.Setenv("AWS_ACCESS_KEY_ID", "ak-test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "sk-test")

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}

	ctx := context.Background()
	arch, err := newS3Archive(ctx, "wal-archive", "svc/", ArchiveConfig{
		SegmentTargetBytes: 1,
		FlushInterval:      10 * time.Millisecond,
		SigningKey:         priv,
		TrustedSegmentKeys: []ed25519.PublicKey{pub},
	}, nil)
	if err != nil {
		t.Fatalf("newS3Archive(zap+pq://): %v", err)
	}
	if err := arch.Append(ctx, "shard-1", 1, makeFrame(t, "shard-1", 1, "payload-1").encode()); err != nil {
		t.Fatalf("Append(1): %v", err)
	}
	if err := arch.Append(ctx, "shard-1", 2, makeFrame(t, "shard-1", 2, "payload-2").encode()); err != nil {
		t.Fatalf("Append(2): %v", err)
	}
	if err := arch.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Re-open and Range-read back over Pure-PQ ZAP.
	arch2, err := newS3Archive(ctx, "wal-archive", "svc/", ArchiveConfig{
		TrustedSegmentKeys: []ed25519.PublicKey{pub},
	}, nil)
	if err != nil {
		t.Fatalf("reopen newS3Archive: %v", err)
	}
	defer arch2.Close()

	seq, err := arch2.Range(ctx, "shard-1", 1, 2)
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	var got []string
	for f, err := range seq {
		if err != nil {
			t.Fatalf("Range iter: %v", err)
		}
		got = append(got, string(f.Payload))
	}
	if len(got) != 2 || got[0] != "payload-1" || got[1] != "payload-2" {
		t.Fatalf("Range got %v, want [payload-1 payload-2]", got)
	}

	// Fail-closed on plaintext zap:// and non-Pure-PQ zap+tls://.
	for _, bad := range []string{"zap://127.0.0.1:18901", "zap+tls://127.0.0.1:18901"} {
		if _, err := parseS3ZAPAddr(bad); !errors.Is(err, transport.ErrPurePQRequired) {
			t.Fatalf("parseS3ZAPAddr(%q) = %v, want ErrPurePQRequired", bad, err)
		}
	}

	// Classical ECDSA server must be rejected fail-closed.
	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ecTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(9),
		Subject:      pkix.Name{CommonName: "classical-s3"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	ecDER, _ := x509.CreateCertificate(rand.Reader, ecTmpl, ecTmpl, &ecKey.PublicKey, ecKey)
	ecCert, _ := x509.ParseCertificate(ecDER)
	ecPool := x509.NewCertPool()
	ecPool.AddCert(ecCert)
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ecLn := tls.NewListener(rawLn, &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{ecDER}, PrivateKey: ecKey}},
		MinVersion:   tls.VersionTLS13,
	})
	defer ecLn.Close()
	go func() {
		for {
			c, err := ecLn.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	cliCfg := pki.clientTLS.Clone()
	cliCfg.RootCAs = ecPool
	if _, err := newS3ZAPArchive(ctx, rawLn.Addr().String(), "wal-archive", "svc/", ArchiveConfig{}, nil, cliCfg); err == nil {
		t.Fatal("expected Pure-PQ S3 ZAP client to reject classical ECDSA server")
	}
}
