// Copyright (c) 2026 Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package network

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	objectwire "hanzo.ai/s3/s3/wire/object"
	"zap-proto.io/go/transport"
)

const (
	s3ZAPDefaultPort = "18901"
	s3ZAPDialTimeout = 5 * time.Second
)

func isS3ZAPEndpoint(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(s, "zap+pq://") ||
		strings.HasPrefix(s, "zap+purepq://") ||
		strings.HasPrefix(s, "zap+tls://") ||
		strings.HasPrefix(s, "zap://")
}

// resolveS3ZAPEndpoint checks S3_ZAP_ENDPOINT (first) and AWS_ENDPOINT_URL
// (when carrying a zap*:// scheme) and enforces fail-closed Pure-PQ mTLS 1.3.
func resolveS3ZAPEndpoint() (addr string, useZAP bool, err error) {
	raw := strings.TrimSpace(os.Getenv("S3_ZAP_ENDPOINT"))
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("S3_ZAP_ADDR"))
	}
	if raw == "" {
		envEP := strings.TrimSpace(os.Getenv("AWS_ENDPOINT_URL"))
		if !isS3ZAPEndpoint(envEP) {
			return "", false, nil
		}
		raw = envEP
	}
	addr, err = parseS3ZAPAddr(raw)
	if err != nil {
		return "", true, err
	}
	return addr, true, nil
}

func parseS3ZAPAddr(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("archive s3 zap: empty endpoint")
	}
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "zap://"), strings.HasPrefix(lower, "http://"):
		return "", fmt.Errorf("archive s3 zap: plaintext endpoint %q refused: %w", s, transport.ErrPurePQRequired)
	case strings.HasPrefix(lower, "zap+tls://"), strings.HasPrefix(lower, "https://"):
		return "", fmt.Errorf("archive s3 zap: non-pure-PQ endpoint %q refused: %w", s, transport.ErrPurePQRequired)
	case strings.HasPrefix(lower, "zap+purepq://"):
		s = strings.TrimRight(s[len("zap+purepq://"):], "/")
	case strings.HasPrefix(lower, "zap+pq://"):
		s = strings.TrimRight(s[len("zap+pq://"):], "/")
	default:
		s = strings.TrimRight(s, "/")
	}
	if s == "" {
		return "", fmt.Errorf("archive s3 zap: missing host:port in %q", raw)
	}
	if _, _, err := net.SplitHostPort(s); err != nil {
		s = net.JoinHostPort(s, s3ZAPDefaultPort)
	}
	return s, nil
}

func firstNonEmptyEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func loadS3ZAPTLSConfig(addr string, override *tls.Config) (*tls.Config, error) {
	var base *tls.Config
	if override != nil {
		base = override.Clone()
	} else {
		base = &tls.Config{}
	}

	certFile := firstNonEmptyEnv("S3_ZAP_TLS_CERT", "HANZO_ZAP_TLS_CERT")
	keyFile := firstNonEmptyEnv("S3_ZAP_TLS_KEY", "HANZO_ZAP_TLS_KEY")
	caFile := firstNonEmptyEnv("S3_ZAP_TLS_CA", "HANZO_ZAP_TLS_CA")
	if dir := strings.TrimSpace(os.Getenv("HANZO_PQ_TLS_DIR")); dir != "" {
		if certFile == "" {
			certFile = filepath.Join(dir, "tls.crt")
		}
		if keyFile == "" {
			keyFile = filepath.Join(dir, "tls.key")
		}
		if caFile == "" {
			caFile = filepath.Join(dir, "ca.crt")
		}
	}

	if base.RootCAs == nil && caFile != "" {
		pemBytes, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("archive s3 zap: read CA %s: %w", caFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("archive s3 zap: no certs in CA %s", caFile)
		}
		base.RootCAs = pool
	}
	if len(base.Certificates) == 0 && (certFile != "" || keyFile != "") {
		if certFile == "" || keyFile == "" {
			return nil, fmt.Errorf("%w: archive s3 zap requires both cert and key", transport.ErrPurePQRequired)
		}
		pair, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("archive s3 zap: load keypair: %w", err)
		}
		base.Certificates = []tls.Certificate{pair}
	}
	if len(base.Certificates) == 0 || base.RootCAs == nil {
		return nil, fmt.Errorf("%w: archive s3 zap requires Pure-PQ mTLS cert, key, and CA (set S3_ZAP_TLS_{CERT,KEY,CA}, HANZO_ZAP_TLS_{CERT,KEY,CA}, or HANZO_PQ_TLS_DIR)",
			transport.ErrPurePQRequired)
	}
	for i := range base.Certificates {
		for j, der := range base.Certificates[i].Certificate {
			parsed, err := x509.ParseCertificate(der)
			if err != nil || !transport.IsPQCert(parsed) {
				return nil, fmt.Errorf("%w: archive s3 zap client cert[%d][%d] must be FIPS 204 ML-DSA", transport.ErrPurePQRequired, i, j)
			}
		}
	}
	if base.ServerName == "" {
		if sn := firstNonEmptyEnv("S3_ZAP_TLS_SERVER_NAME", "HANZO_ZAP_TLS_SERVER_NAME"); sn != "" {
			base.ServerName = sn
		} else if host, _, err := net.SplitHostPort(addr); err == nil && host != "" {
			base.ServerName = host
		}
	}
	base.SessionTicketsDisabled = true
	return transport.PurePQTLSConfig(base), nil
}

// s3ZAPUpload speaks the native binary 14-RPC HanzoS3Object ZAP protocol
// (:18901) unconditionally over Pure-PQ mTLS 1.3 (ML-KEM-1024 + FIPS 204 ML-DSA),
// eliminating HTTP/XML archive traffic inside the cluster.
type s3ZAPUpload struct {
	addr   string
	bucket string
	tlsCfg *tls.Config
	cap    []byte

	mu   sync.Mutex
	conn transport.Conn
}

func newS3ZAPArchive(ctx context.Context, addr, bucket, svcPrefix string, cfg ArchiveConfig, m *ArchiveMetrics, tlsOverride *tls.Config) (*s3Archive, error) {
	tlsCfg, err := loadS3ZAPTLSConfig(addr, tlsOverride)
	if err != nil {
		return nil, err
	}
	ak := firstNonEmptyEnv("AWS_ACCESS_KEY_ID", "S3_ACCESS_KEY", "S3_ADMIN_ACCESS_KEY")
	sk := firstNonEmptyEnv("AWS_SECRET_ACCESS_KEY", "S3_SECRET_KEY", "S3_ADMIN_SECRET_KEY")
	token := os.Getenv("AWS_SESSION_TOKEN")
	var capBytes []byte
	if ak != "" || sk != "" || token != "" {
		capBytes = objectwire.NewAuthCapability(objectwire.AuthCapabilityInput{
			AccessKey:    ak,
			SecretKey:    sk,
			SessionToken: token,
		})
	}

	up := &s3ZAPUpload{
		addr:   addr,
		bucket: bucket,
		tlsCfg: tlsCfg,
		cap:    capBytes,
	}
	ok, err := up.bucketExists(ctx)
	if err != nil {
		_ = up.close()
		return nil, fmt.Errorf("archive s3 zap: bucket check %s: %w", bucket, err)
	}
	if !ok {
		_ = up.close()
		return nil, fmt.Errorf("archive s3 zap: bucket %q does not exist", bucket)
	}
	return &s3Archive{
		archiveWriter: newArchiveWriter(up, svcPrefix, cfg, m),
		bucket:        bucket,
	}, nil
}

func (u *s3ZAPUpload) getConn(ctx context.Context) (transport.Conn, error) {
	u.mu.Lock()
	if u.conn != nil {
		c := u.conn
		u.mu.Unlock()
		return c, nil
	}
	u.mu.Unlock()

	dialCtx, cancel := context.WithTimeout(ctx, s3ZAPDialTimeout)
	defer cancel()
	c, err := transport.DialContextStripedPurePQ(dialCtx, "tcp", u.addr, u.tlsCfg, max(1, transport.DefaultLanes()))
	if err != nil {
		return nil, err
	}

	u.mu.Lock()
	if u.conn != nil {
		existing := u.conn
		u.mu.Unlock()
		_ = c.Close()
		return existing, nil
	}
	u.conn = c
	u.mu.Unlock()
	return c, nil
}

func (u *s3ZAPUpload) resetConn(bad transport.Conn) {
	u.mu.Lock()
	if u.conn == bad {
		u.conn = nil
	}
	u.mu.Unlock()
	if bad != nil {
		_ = bad.Close()
	}
}

func (u *s3ZAPUpload) withClient(ctx context.Context, fn func(*objectwire.HanzoS3ObjectClient) error) error {
	for attempt := 0; attempt < 2; attempt++ {
		c, err := u.getConn(ctx)
		if err != nil {
			return err
		}
		err = fn(objectwire.NewHanzoS3ObjectClient(c, u.cap))
		if err == nil {
			return nil
		}
		var rpcErr *objectwire.RPCError
		if errors.As(err, &rpcErr) {
			return err
		}
		u.resetConn(c)
		if ctx.Err() != nil {
			return err
		}
	}
	return fmt.Errorf("archive s3 zap %s: transport retry exhausted", u.addr)
}

func (u *s3ZAPUpload) bucketExists(ctx context.Context) (bool, error) {
	var exists bool
	err := u.withClient(ctx, func(cli *objectwire.HanzoS3ObjectClient) error {
		req := objectwire.NewBucketExistsRequest(objectwire.BucketExistsRequestInput{Bucket: u.bucket})
		_, body, err := cli.BucketExists(req)
		if err != nil {
			return err
		}
		resp, err := objectwire.WrapBucketExistsResponse(body)
		if err != nil {
			return err
		}
		exists = resp.Exists()
		return nil
	})
	return exists, err
}

func (u *s3ZAPUpload) put(ctx context.Context, key string, body []byte) error {
	return u.withClient(ctx, func(cli *objectwire.HanzoS3ObjectClient) error {
		req := objectwire.NewPutObjectRequest(objectwire.PutObjectRequestInput{
			Bucket:      u.bucket,
			Key:         key,
			Data:        body,
			ContentType: "application/octet-stream",
		})
		_, _, err := cli.PutObject(req)
		if err != nil {
			return fmt.Errorf("s3 zap put %s/%s: %w", u.bucket, key, err)
		}
		return nil
	})
}

func (u *s3ZAPUpload) get(ctx context.Context, key string) ([]byte, error) {
	var data []byte
	err := u.withClient(ctx, func(cli *objectwire.HanzoS3ObjectClient) error {
		req := objectwire.NewGetObjectRequest(objectwire.GetObjectRequestInput{
			Bucket: u.bucket,
			Key:    key,
		})
		_, body, err := cli.GetObject(req)
		if err != nil {
			return fmt.Errorf("s3 zap get %s/%s: %w", u.bucket, key, err)
		}
		resp, err := objectwire.WrapGetObjectResponse(body)
		if err != nil {
			return err
		}
		data = append([]byte(nil), resp.Data()...)
		return nil
	})
	return data, err
}

func (u *s3ZAPUpload) list(ctx context.Context, prefix string) ([]string, error) {
	var out []string
	marker := ""
	for {
		var truncated bool
		var nextMarker string
		err := u.withClient(ctx, func(cli *objectwire.HanzoS3ObjectClient) error {
			req := objectwire.NewListObjectsRequest(objectwire.ListObjectsRequestInput{
				Bucket:  u.bucket,
				Prefix:  prefix,
				Marker:  marker,
				MaxKeys: 1000,
			})
			_, body, err := cli.ListObjects(req)
			if err != nil {
				return fmt.Errorf("s3 zap list %s/%s: %w", u.bucket, prefix, err)
			}
			resp, err := objectwire.WrapListObjectsResponse(body)
			if err != nil {
				return err
			}
			objs := resp.Objects()
			for i := 0; i < objs.Len(); i++ {
				info := objectwire.ObjectInfoFromObject(objs.ObjectAt(i))
				out = append(out, strings.Clone(info.Key()))
			}
			truncated = resp.IsTruncated()
			nextMarker = strings.Clone(resp.NextMarker())
			return nil
		})
		if err != nil {
			return nil, err
		}
		if !truncated || nextMarker == "" || nextMarker == marker {
			break
		}
		marker = nextMarker
	}
	return out, nil
}

func (u *s3ZAPUpload) close() error {
	u.mu.Lock()
	c := u.conn
	u.conn = nil
	u.mu.Unlock()
	if c != nil {
		return c.Close()
	}
	return nil
}

func (u *s3ZAPUpload) scheme() string { return "s3+zap+pq" }
