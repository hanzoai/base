// The wire base reaches Hanzo IAM on.
//
// IAM answers the same route tree over HTTPS and Pure Native Binary PQ ZAP
// (0x82 OpRequest / 0x83 OpResponse / 0x84 StreamFrame, NextProtos nil).
// An https:// endpoint keeps net/http; zap+native+pq://, zap+pq://,
// zap+purepq://, zap://, a bare host:port, or a local unix socket carries the
// same net/http request over Pure Native Binary ZAP (with strict Pure-PQ mTLS
// 1.3 ML-KEM-1024 + ML-DSA on TCP). Legacy ZAP-HTTP/1.0 schemes (zap-http://,
// zap+http://, zaphttp://) and non-PQ zap+tls:// fail closed.
package org

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"hanzo.ai/base/tools/zappq"
	"zap-proto.io/go/transport"
)

const (
	zapPQScheme       = zappq.SchemePQ
	zapPurePQScheme   = zappq.SchemePurePQ
	zapNativePQScheme = zappq.SchemeNativePQ
)

// ErrZapHTTPForbidden is returned fail-closed when a legacy ZAP-HTTP/1.0
// scheme is configured.
var ErrZapHTTPForbidden = zappq.ErrZapHTTPForbidden

// resolveIAM turns a configured endpoint into the base URL requests are built
// against and the client that carries them.
//
// Schemes:
//   - "http://" / "https://"                                      -> standard net/http
//   - "zap-http://" / "zap+http://" / "zaphttp://"                -> refused fail-closed (ErrZapHTTPForbidden)
//   - "zap+tls://"                                                -> refused fail-closed (transport.ErrPurePQRequired)
//   - "zap://" (canonical) / "zap+pq://" / "zap+purepq://" /
//     "zap+native+pq://"                                          -> Pure Native Binary ZAP (0x82/0x83/0x84) over fail-closed Pure-PQ mTLS 1.3 (ML-KEM-1024 + ML-DSA-65, NextProtos nil; port-less authorities default to zappq.DefaultPort "9999")
//   - "unix://" / local socket path                               -> Pure Native Binary ZAP over local loopback UDS IPC
//   - bare host[:port]                                            -> Pure Native Binary ZAP (strict Pure-PQ TLS 1.3 on TCP; port-less defaults to zappq.DefaultPort "9999")
func resolveIAM(endpoint string, timeout time.Duration) (baseURL string, client *http.Client) {
	ep := strings.TrimSpace(endpoint)
	if ep == "" {
		ep = "https://hanzo.id"
	}
	ep = strings.TrimRight(ep, "/")

	low := strings.ToLower(ep)
	purePQ := false
	switch {
	case strings.HasPrefix(low, "http://"), strings.HasPrefix(low, "https://"):
		return ep, &http.Client{Timeout: timeout}
	case zappq.IsZapHTTPScheme(low):
		return "http://forbidden", &http.Client{
			Timeout:   timeout,
			Transport: zappq.ErrorTransport{Err: fmt.Errorf("%w: %q", ErrZapHTTPForbidden, ep)},
		}
	case strings.HasPrefix(low, "zap+tls://"):
		err := fmt.Errorf("iam zap: non-pure-PQ endpoint %q refused: %w", ep, transport.ErrPurePQRequired)
		return "http://iam.invalid", &http.Client{Timeout: timeout, Transport: zappq.ErrorTransport{Err: err}}
	case strings.HasPrefix(low, zappq.SchemeUnix):
		ep = ep[len(zappq.SchemeUnix):]
	case strings.HasPrefix(low, zapNativePQScheme):
		ep = ep[len(zapNativePQScheme):]
		purePQ = true
	case strings.HasPrefix(low, zapPurePQScheme):
		ep = ep[len(zapPurePQScheme):]
		purePQ = true
	case strings.HasPrefix(low, zapPQScheme):
		ep = ep[len(zapPQScheme):]
		purePQ = true
	case strings.HasPrefix(low, zapScheme):
		ep = ep[len(zapScheme):]
		purePQ = true
	}

	netw := networkOf(ep)
	if netw == "tcp" {
		ep = zappq.WithDefaultPort(ep)
	}
	zt := &zapTransport{
		network: netw,
		addr:    ep,
		timeout: timeout,
		purePQ:  purePQ,
	}
	zt.rt = zappq.NewTransport(netw, ep, timeout, purePQ, zt.dial)

	client = &http.Client{
		Timeout:   timeout,
		Transport: zt,
	}
	if netw == "unix" {
		// A socket path is not an authority, so it cannot go in the URL. The
		// transport already holds the path it dials; the URL only has to name
		// something http.NewRequest will parse.
		return "http://iam", client
	}
	return "http://" + ep, client
}

func envRequirePQ() bool {
	return zappq.EnvRequirePQ()
}

func firstNonEmptyIAMEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func loadPurePQIAMTLS(addr string, override *tls.Config, requireMTLS bool) (*tls.Config, error) {
	var cfg *tls.Config
	if override != nil {
		cfg = override.Clone()
	} else {
		cfg = &tls.Config{}
	}

	certFile := firstNonEmptyIAMEnv("IAM_ZAP_TLS_CERT", "HANZO_ZAP_TLS_CERT", "ZAP_TLS_CERT")
	keyFile := firstNonEmptyIAMEnv("IAM_ZAP_TLS_KEY", "HANZO_ZAP_TLS_KEY", "ZAP_TLS_KEY")
	caFile := firstNonEmptyIAMEnv("IAM_ZAP_TLS_CA", "HANZO_ZAP_TLS_CA", "ZAP_TLS_CA")
	dir := firstNonEmptyIAMEnv("HANZO_PQ_TLS_DIR", "ZAP_TLS_DIR")
	if dir == "" && caFile == "" && certFile == "" && keyFile == "" && !requireMTLS {
		for _, candidate := range []string{"/etc/hanzo/pq-zap-tls", "/etc/hanzo/pq-tls"} {
			if _, err := os.Stat(filepath.Join(candidate, "ca.crt")); err == nil {
				dir = candidate
				break
			}
		}
	}
	if dir != "" {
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

	if cfg.RootCAs == nil && caFile != "" {
		pemBytes, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("iam zap: read CA %s: %w", caFile, err)
		}
		pool, err := zappq.ParsePurePQCAPool(pemBytes)
		if err != nil {
			return nil, fmt.Errorf("iam zap: %w", err)
		}
		cfg.RootCAs = pool
	}
	if len(cfg.Certificates) == 0 && (certFile != "" || keyFile != "") {
		if certFile == "" || keyFile == "" {
			return nil, fmt.Errorf("%w: iam zap requires both cert and key", transport.ErrPurePQRequired)
		}
		pair, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("iam zap: load client keypair: %w", err)
		}
		cfg.Certificates = []tls.Certificate{pair}
	}
	if requireMTLS && (len(cfg.Certificates) == 0 || cfg.RootCAs == nil) {
		return nil, fmt.Errorf("%w: iam zap requires Pure-PQ mTLS cert, key, and CA (set IAM_ZAP_TLS_{CERT,KEY,CA}, HANZO_ZAP_TLS_{CERT,KEY,CA}, or HANZO_PQ_TLS_DIR)",
			transport.ErrPurePQRequired)
	}
	for i := range cfg.Certificates {
		for j, der := range cfg.Certificates[i].Certificate {
			parsed, err := x509.ParseCertificate(der)
			if err != nil || !transport.IsPQCert(parsed) {
				return nil, fmt.Errorf("%w: iam zap client cert[%d][%d] must be FIPS 204 ML-DSA", transport.ErrPurePQRequired, i, j)
			}
		}
	}
	if cfg.ServerName == "" {
		if sn := firstNonEmptyIAMEnv("IAM_ZAP_TLS_SERVER_NAME", "HANZO_ZAP_TLS_SERVER_NAME", "ZAP_TLS_SERVER_NAME"); sn != "" {
			cfg.ServerName = sn
		} else if host, _, err := net.SplitHostPort(addr); err == nil && host != "" {
			cfg.ServerName = host
		} else {
			cfg.ServerName = addr
		}
	}
	return zappq.HardenPurePQTLS(cfg), nil
}

// networkOf reads the plumbing off the address shape: a filesystem path is a
// unix socket, anything else is host:port.
func networkOf(addr string) string {
	return zappq.NetworkOf(addr)
}

// zapTransport carries a net/http request over Pure Native Binary PQ ZAP
// (0x82 OpRequest / 0x83 OpResponse / 0x84 StreamFrame, NextProtos nil).
type zapTransport struct {
	network string
	addr    string
	timeout time.Duration
	purePQ  bool
	rt      *zappq.Transport
}

func (z *zapTransport) dial(ctx context.Context) (net.Conn, error) {
	dialTimeout := z.timeout
	if dialTimeout <= 0 {
		dialTimeout = 10 * time.Second
	}
	d := &net.Dialer{Timeout: dialTimeout}
	if z.network == "unix" {
		return d.DialContext(ctx, "unix", z.addr)
	}
	requireMTLS := z.purePQ || envRequirePQ()
	tlsCfg, err := loadPurePQIAMTLS(z.addr, nil, requireMTLS)
	if err != nil {
		return nil, err
	}
	raw, err := d.DialContext(ctx, "tcp", z.addr)
	if err != nil {
		return nil, err
	}
	if tcp, ok := raw.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
		_ = tcp.SetKeepAlive(true)
		_ = tcp.SetKeepAlivePeriod(30 * time.Second)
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

func (z *zapTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rt := z.rt
	if rt == nil {
		rt = zappq.NewTransport(z.network, z.addr, z.timeout, z.purePQ, z.dial)
	}
	resp, err := rt.RoundTrip(r)
	if err != nil {
		return nil, fmt.Errorf("iam: %w", err)
	}
	return resp, nil
}

// readAddress is where a read goes: the service, if it was named separately
// from the brand, and the brand otherwise.
//
// Only minting has to address the brand, because the issuer it stamps comes
// from the host it was asked on. Everything else answers about the credential
// presented, so it can take the shorter path.
func readAddress(c Config) string {
	if addr := strings.TrimSpace(c.IAMAddress); addr != "" {
		return addr
	}
	return c.IAMEndpoint
}
