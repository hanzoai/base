// The wire base reaches Hanzo IAM on.
//
// IAM is a zip app (github.com/zap-proto/zip). zip serves ONE route tree across
// every address it listens on, and the address SCHEME names the transport: a
// bare host:port is ZAP, "http://" is HTTP. IAM's deployment listens on both —
// `iam serve --zap :9653 --http http://:8000` — so /v1/iam/oauth/userinfo,
// /v1/iam/users and the JWKS answer identically on either wire.
//
// So this is not a second client, a second protocol, or a second set of paths.
// It is the same request, addressed the same way, carried over the transport the
// configured endpoint names — the one vocabulary zip already uses for Listen and
// Mount. An https:// endpoint keeps net/http exactly as before.
//
// What the ZAP address buys is the hop, not the encoding: https://hanzo.id
// leaves the cluster, crosses the public edge and comes back to a pod one hop
// away, and it ties base's credential path to that edge being up. zap://
// iam.hanzo.svc.cluster.local:9653 is the pod.
package org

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
	"hanzo.ai/base/tools/zappq"
	"zap-proto.io/go/transport"
	zaphttp "zap-proto.io/http"
)

const (
	zapPQScheme     = "zap+pq://"
	zapPurePQScheme = "zap+purepq://"
)

// resolveIAM turns a configured endpoint into the base URL requests are built
// against and the client that carries them.
//
// The returned base URL always carries an http:// or https:// scheme, because
// that is what http.NewRequest parses and what every call site here already
// concatenates paths onto. On the ZAP wire that scheme is ADDRESSING ONLY — the
// round tripper dials ZAP and never opens a TCP HTTP connection — which is why
// the endpoint an operator writes, not the URL a request carries, is what
// selects the transport.
//
// Schemes:
//   - "http://" / "https://"         -> standard net/http
//   - "zap+pq://" / "zap+purepq://"  -> native ZAP over fail-closed Pure-PQ mTLS 1.3 (ML-KEM-1024 + ML-DSA)
//   - "zap://" / bare host:port/unix -> native ZAP (upgraded to Pure-PQ mTLS 1.3 when HANZO_ZAP_REQUIRE_PQ=true)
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
	case strings.HasPrefix(low, "zap+tls://"):
		err := fmt.Errorf("iam zap: non-pure-PQ endpoint %q refused: %w", ep, transport.ErrPurePQRequired)
		return "http://iam.invalid", &http.Client{Timeout: timeout, Transport: zappq.ErrorTransport{Err: err}}
	case strings.HasPrefix(low, zapPurePQScheme):
		ep = ep[len(zapPurePQScheme):]
		purePQ = true
	case strings.HasPrefix(low, zapPQScheme):
		ep = ep[len(zapPQScheme):]
		purePQ = true
	case strings.HasPrefix(low, zapScheme):
		ep = ep[len(zapScheme):]
	}

	netw := networkOf(ep)
	tr := zaphttp.Dial(netw, ep)
	if purePQ || (netw == "tcp" && envRequirePQ()) {
		tr.SetDialContext(purePQIAMDialer(ep, nil))
	}

	// A bare address is ZAP, matching zip's DefaultScheme: one vocabulary for
	// where a service is, whichever direction you are going.
	client = &http.Client{
		Timeout:   timeout,
		Transport: &zapTransport{tr: tr, purePQ: purePQ},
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
	v := strings.ToLower(strings.TrimSpace(os.Getenv("HANZO_ZAP_REQUIRE_PQ")))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

func firstNonEmptyIAMEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func loadPurePQIAMTLS(addr string, override *tls.Config) (*tls.Config, error) {
	var cfg *tls.Config
	if override != nil {
		cfg = override.Clone()
	} else {
		cfg = &tls.Config{}
	}

	certFile := firstNonEmptyIAMEnv("IAM_ZAP_TLS_CERT", "HANZO_ZAP_TLS_CERT")
	keyFile := firstNonEmptyIAMEnv("IAM_ZAP_TLS_KEY", "HANZO_ZAP_TLS_KEY")
	caFile := firstNonEmptyIAMEnv("IAM_ZAP_TLS_CA", "HANZO_ZAP_TLS_CA")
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

	if cfg.RootCAs == nil && caFile != "" {
		pemBytes, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("iam zap: read CA %s: %w", caFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("iam zap: no valid certs in CA %s", caFile)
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
	if len(cfg.Certificates) == 0 || cfg.RootCAs == nil {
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
		if sn := firstNonEmptyIAMEnv("IAM_ZAP_TLS_SERVER_NAME", "HANZO_ZAP_TLS_SERVER_NAME"); sn != "" {
			cfg.ServerName = sn
		} else if host, _, err := net.SplitHostPort(addr); err == nil && host != "" {
			cfg.ServerName = host
		}
	}
	cfg.SessionTicketsDisabled = true
	return transport.PurePQTLSConfig(cfg), nil
}

func purePQIAMDialer(addr string, override *tls.Config) func(ctx context.Context, network, target string) (net.Conn, error) {
	return func(ctx context.Context, network, target string) (net.Conn, error) {
		tlsCfg, err := loadPurePQIAMTLS(addr, override)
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

// networkOf reads the plumbing off the address shape the way zip's own
// (unexported) networkOf does: a filesystem path is a unix socket, anything
// else is host:port. It must agree with zip's, or a socket address would be
// dialed as tcp.
func networkOf(addr string) string {
	if strings.HasPrefix(addr, "/") || strings.HasPrefix(addr, "./") || strings.HasPrefix(addr, "@") {
		return "unix"
	}
	return "tcp"
}

// zapTransport carries a net/http request over ZAP frames.
//
// It exists because every call in this package is written against net/http and
// should stay that way: the request built, the headers set and the JSON decoded
// are identical on both wires, so there is one client and one set of call sites
// rather than a parallel implementation per transport. Only the bytes change.
type zapTransport struct {
	tr     *zaphttp.Transport
	purePQ bool
}

func (z *zapTransport) RoundTrip(r *http.Request) (*http.Response, error) {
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
		r.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("iam: read request body: %w", err)
		}
		req.SetBody(body)
	}

	if err := z.tr.Do(req, resp); err != nil {
		return nil, fmt.Errorf("iam: zap %s: %w", r.URL.Host, err)
	}

	// Copy before the deferred release: both the header values and the body
	// point into buffers fasthttp reuses for the next request on this conn.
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
