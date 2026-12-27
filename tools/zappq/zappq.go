// Copyright (c) 2026 Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: MIT

// Package zappq provides shared fail-closed Pure-PQ mTLS 1.3 ZAP transport
// helpers (ML-KEM-1024 + FIPS 204 ML-DSA) for internal Hanzo Base clients.
//
// Supported schemes:
//   - "zap+pq://" / "zap+purepq://" -> native ZAP over fail-closed Pure-PQ mTLS 1.3
//   - "zap+tls://"                  -> refused fail-closed (transport.ErrPurePQRequired)
//   - "zap://"                      -> refused when strictPQ is true; otherwise upgraded
//                                      to Pure-PQ mTLS 1.3 when HANZO_ZAP_REQUIRE_PQ=true
//   - "http://" / "https://"        -> standard net/http (unchanged)
package zappq

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/valyala/fasthttp"
	"zap-proto.io/go/transport"
	zaphttp "zap-proto.io/http"
)

const (
	SchemePQ     = "zap+pq://"
	SchemePurePQ = "zap+purepq://"
	SchemeTLS    = "zap+tls://"
	SchemePlain  = "zap://"
)

// EnvRequirePQ reports whether HANZO_ZAP_REQUIRE_PQ requests Pure-PQ mTLS 1.3
// upgrade for bare / zap:// endpoints.
func EnvRequirePQ() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("HANZO_ZAP_REQUIRE_PQ")))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

// IsZAPEndpoint reports whether raw begins with any zap*:// scheme.
func IsZAPEndpoint(raw string) bool {
	low := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(low, SchemePQ) ||
		strings.HasPrefix(low, SchemePurePQ) ||
		strings.HasPrefix(low, SchemeTLS) ||
		strings.HasPrefix(low, SchemePlain)
}

// IsPurePQEndpoint reports whether raw explicitly selects Pure-PQ ZAP.
func IsPurePQEndpoint(raw string) bool {
	low := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(low, SchemePQ) || strings.HasPrefix(low, SchemePurePQ)
}

// NetworkOf returns "unix" for filesystem socket paths and "tcp" otherwise.
func NetworkOf(addr string) string {
	if strings.HasPrefix(addr, "/") || strings.HasPrefix(addr, "./") || strings.HasPrefix(addr, "@") {
		return "unix"
	}
	return "tcp"
}

// ParseAddr parses a ZAP endpoint (optionally carrying a path suffix) into the
// dial authority, optional path suffix, and whether Pure-PQ mTLS 1.3 is required.
//
// When strictPQ is true, plaintext "zap://" is refused with transport.ErrPurePQRequired.
// "zap+tls://" is always refused with transport.ErrPurePQRequired.
func ParseAddr(raw string, strictPQ bool) (addr, suffix string, purePQ bool, err error) {
	s := strings.TrimSpace(raw)
	low := strings.ToLower(s)
	switch {
	case strings.HasPrefix(low, SchemeTLS):
		return "", "", true, fmt.Errorf("zappq: non-pure-PQ endpoint %q refused: %w", s, transport.ErrPurePQRequired)
	case strings.HasPrefix(low, SchemePurePQ):
		s = s[len(SchemePurePQ):]
		purePQ = true
	case strings.HasPrefix(low, SchemePQ):
		s = s[len(SchemePQ):]
		purePQ = true
	case strings.HasPrefix(low, SchemePlain):
		if strictPQ {
			return "", "", true, fmt.Errorf("zappq: plaintext endpoint %q refused: %w", s, transport.ErrPurePQRequired)
		}
		s = s[len(SchemePlain):]
		purePQ = EnvRequirePQ()
	default:
		if NetworkOf(s) == "tcp" && EnvRequirePQ() {
			purePQ = true
		}
	}

	// Unix socket paths start with "/", "./", or "@" and carry no HTTP path suffix.
	if NetworkOf(s) == "unix" {
		if s == "" {
			return "", "", purePQ, fmt.Errorf("zappq: empty socket path in %q", raw)
		}
		return s, "", purePQ, nil
	}

	// Split optional path/query suffix from authority (host:port/v1/...).
	if idx := strings.IndexByte(s, '/'); idx >= 0 {
		suffix = strings.TrimRight(s[idx:], "/")
		s = s[:idx]
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", "", purePQ, fmt.Errorf("zappq: missing host:port in %q", raw)
	}
	return s, suffix, purePQ, nil
}

func firstNonEmptyEnv(keys ...string) string {
	for _, k := range keys {
		if k == "" {
			continue
		}
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

// LoadTLSConfig builds a fail-closed Pure-PQ mTLS 1.3 *tls.Config (ML-KEM-1024 +
// FIPS 204 ML-DSA) from <envPrefix>_ZAP_TLS_{CERT,KEY,CA},
// HANZO_ZAP_TLS_{CERT,KEY,CA}, or HANZO_PQ_TLS_DIR/{tls.crt,tls.key,ca.crt}.
func LoadTLSConfig(addr string, override *tls.Config, isServer bool, envPrefix string) (*tls.Config, error) {
	var cfg *tls.Config
	if override != nil {
		cfg = override.Clone()
	} else {
		cfg = &tls.Config{}
	}

	var pCert, pKey, pCA, pSN string
	if p := strings.TrimSpace(envPrefix); p != "" {
		p = strings.ToUpper(p)
		pCert = p + "_ZAP_TLS_CERT"
		pKey = p + "_ZAP_TLS_KEY"
		pCA = p + "_ZAP_TLS_CA"
		pSN = p + "_ZAP_TLS_SERVER_NAME"
	}

	certFile := firstNonEmptyEnv(pCert, "HANZO_ZAP_TLS_CERT")
	keyFile := firstNonEmptyEnv(pKey, "HANZO_ZAP_TLS_KEY")
	caFile := firstNonEmptyEnv(pCA, "HANZO_ZAP_TLS_CA")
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

	if caFile != "" {
		pemBytes, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("zappq: read CA %s: %w", caFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("zappq: no valid certs in CA %s", caFile)
		}
		if isServer && cfg.ClientCAs == nil {
			cfg.ClientCAs = pool
		}
		if !isServer && cfg.RootCAs == nil {
			cfg.RootCAs = pool
		}
	}

	if len(cfg.Certificates) == 0 && (certFile != "" || keyFile != "") {
		if certFile == "" || keyFile == "" {
			return nil, fmt.Errorf("%w: requires both cert and key", transport.ErrPurePQRequired)
		}
		pair, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("zappq: load keypair: %w", err)
		}
		cfg.Certificates = []tls.Certificate{pair}
	}

	if len(cfg.Certificates) == 0 {
		return nil, fmt.Errorf("%w: missing Pure-PQ mTLS cert/key (set %s, HANZO_ZAP_TLS_{CERT,KEY,CA}, or HANZO_PQ_TLS_DIR)",
			transport.ErrPurePQRequired, envHint(envPrefix))
	}
	if isServer && cfg.ClientCAs == nil {
		return nil, fmt.Errorf("%w: missing Pure-PQ mTLS client CA", transport.ErrPurePQRequired)
	}
	if !isServer && cfg.RootCAs == nil {
		return nil, fmt.Errorf("%w: missing Pure-PQ mTLS root CA (set %s, HANZO_ZAP_TLS_CA, or HANZO_PQ_TLS_DIR)",
			transport.ErrPurePQRequired, envHint(envPrefix))
	}

	for i := range cfg.Certificates {
		for j, der := range cfg.Certificates[i].Certificate {
			parsed, err := x509.ParseCertificate(der)
			if err != nil || !transport.IsPQCert(parsed) {
				return nil, fmt.Errorf("%w: cert[%d][%d] must be FIPS 204 ML-DSA", transport.ErrPurePQRequired, i, j)
			}
		}
	}

	if isServer {
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
	} else if cfg.ServerName == "" {
		if sn := firstNonEmptyEnv(pSN, "HANZO_ZAP_TLS_SERVER_NAME"); sn != "" {
			cfg.ServerName = sn
		} else if host, _, err := net.SplitHostPort(addr); err == nil && host != "" {
			cfg.ServerName = host
		}
	}
	cfg.SessionTicketsDisabled = true
	return transport.PurePQTLSConfig(cfg), nil
}

func envHint(prefix string) string {
	if p := strings.TrimSpace(prefix); p != "" {
		return strings.ToUpper(p) + "_ZAP_TLS_{CERT,KEY,CA}"
	}
	return "HANZO_ZAP_TLS_{CERT,KEY,CA}"
}

// DialTLS returns a dialer that establishes a fail-closed Pure-PQ mTLS 1.3
// connection and verifies transport.VerifyPurePQTLSState before returning.
func DialTLS(addr string, override *tls.Config, envPrefix string) func(ctx context.Context, network, target string) (net.Conn, error) {
	return func(ctx context.Context, network, target string) (net.Conn, error) {
		tlsCfg, err := LoadTLSConfig(addr, override, false, envPrefix)
		if err != nil {
			return nil, err
		}
		d := &net.Dialer{Timeout: 5 * time.Second}
		raw, err := d.DialContext(ctx, network, target)
		if err != nil {
			return nil, err
		}
		tc := tls.Client(raw, tlsCfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = tc.Close()
			return nil, err
		}
		st := tc.ConnectionState()
		if err := transport.VerifyPurePQTLSState(&st); err != nil {
			_ = tc.Close()
			return nil, err
		}
		return tc, nil
	}
}

// Transport bridges net/http requests over native ZAP binary frames.
type Transport struct {
	tr     *zaphttp.Transport
	purePQ bool
}

// PurePQ reports whether this transport enforces Pure-PQ mTLS 1.3.
func (z *Transport) PurePQ() bool { return z != nil && z.purePQ }

// RoundTrip implements http.RoundTripper.
func (z *Transport) RoundTrip(r *http.Request) (*http.Response, error) {
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	req.Header.SetMethod(r.Method)
	req.SetRequestURI(r.URL.String())
	req.SetHost(r.URL.Host)
	for name, values := range r.Header {
		for _, v := range values {
			req.Header.Add(name, v)
		}
	}
	if r.Body != nil {
		body, err := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("zappq: read request body: %w", err)
		}
		req.SetBody(body)
	}

	if err := z.tr.Do(req, resp); err != nil {
		return nil, fmt.Errorf("zappq: zap %s: %w", r.URL.Host, err)
	}

	header := make(http.Header)
	resp.Header.VisitAll(func(k, v []byte) {
		header.Add(string(k), string(v))
	})
	body := append([]byte(nil), resp.Body()...)

	return &http.Response{
		Status:        fmt.Sprintf("%d %s", resp.StatusCode(), http.StatusText(resp.StatusCode())),
		StatusCode:    resp.StatusCode(),
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        header,
		Body:          io.NopCloser(strings.NewReader(string(body))),
		ContentLength: int64(len(body)),
		Request:       r,
	}, nil
}

// ErrorTransport is a fail-closed http.RoundTripper that always returns Err.
type ErrorTransport struct {
	Err error
}

// RoundTrip implements http.RoundTripper by failing closed.
func (e ErrorTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, e.Err
}

// ResolveHTTP resolves an internal service endpoint into an http.Request-safe
// base URL and an *http.Client backed by either standard net/http (for
// http:// / https://) or native ZAP (for zap+pq://, zap+purepq://, zap://, or
// bare addresses).
//
// When strictPQ is true, plaintext zap:// and non-Pure-PQ zap+tls:// are
// refused fail-closed with transport.ErrPurePQRequired.
func ResolveHTTP(endpoint string, timeout time.Duration, envPrefix string, strictPQ bool) (baseURL string, client *http.Client, isZAP bool, purePQ bool, err error) {
	ep := strings.TrimSpace(endpoint)
	if ep == "" {
		return "", &http.Client{Timeout: timeout}, false, false, nil
	}
	ep = strings.TrimRight(ep, "/")
	low := strings.ToLower(ep)
	if strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") {
		return ep, &http.Client{Timeout: timeout}, false, false, nil
	}

	addr, suffix, pq, err := ParseAddr(ep, strictPQ)
	if err != nil {
		return "", &http.Client{Timeout: timeout, Transport: ErrorTransport{Err: err}}, true, true, err
	}

	netw := NetworkOf(addr)
	tr := zaphttp.Dial(netw, addr)
	if pq {
		tr.SetDialContext(DialTLS(addr, nil, envPrefix))
	}

	client = &http.Client{
		Timeout:   timeout,
		Transport: &Transport{tr: tr, purePQ: pq},
	}
	if netw == "unix" {
		return "http://zap" + suffix, client, true, pq, nil
	}
	return "http://" + addr + suffix, client, true, pq, nil
}
