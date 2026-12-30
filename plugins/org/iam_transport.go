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
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"time"

	"hanzo.ai/base/tools/zappq"
	zaplib "lux.network/zap"
	"zap-proto.io/go/transport"
)

const (
	zapPQScheme       = "zap+pq://"
	zapPurePQScheme   = "zap+purepq://"
	zapNativePQScheme = "zap+native+pq://"

	iamZAPMsgOpRequest   uint16 = 0x82
	iamZAPMsgOpResponse  uint16 = 0x83
	iamZAPMsgStreamFrame uint16 = 0x84

	iamZAPEdgeFlagStreaming uint32 = 1 << 2
	iamZAPStreamFlagEnd     uint32 = 1 << 1
	iamZAPMaxFrameSize      uint32 = 64 << 20

	iamZAPOpReqOpID     = 16
	iamZAPOpReqHeaders  = 48
	iamZAPOpReqPayload  = 56
	iamZAPOpReqSlotSize = 64

	iamZAPOpRespStatus    = 0
	iamZAPOpRespEdgeFlags = 4
	iamZAPOpRespHeaders   = 8
	iamZAPOpRespPayload   = 16
	iamZAPOpRespSlotSize  = 24

	iamZAPSFSeq      = 0
	iamZAPSFFlags    = 8
	iamZAPSFStreamID = 16
	iamZAPSFData     = 24
	iamZAPSFSlotSize = 32
)

// ErrZapHTTPForbidden is returned fail-closed when a legacy ZAP-HTTP/1.0
// scheme is configured.
var ErrZapHTTPForbidden = errors.New("iam: legacy ZAP-HTTP/1.0 scheme is forbidden; use Pure Native Binary PQ ZAP (zap+pq://)")

type iamZAPHeaderPair struct {
	Key   string
	Value string
}

// resolveIAM turns a configured endpoint into the base URL requests are built
// against and the client that carries them.
//
// Schemes:
//   - "http://" / "https://"                                -> standard net/http
//   - "zap-http://" / "zap+http://" / "zaphttp://"          -> refused fail-closed (ErrZapHTTPForbidden)
//   - "zap+tls://"                                          -> refused fail-closed (transport.ErrPurePQRequired)
//   - "zap+native+pq://" / "zap+pq://" / "zap+purepq://"    -> Pure Native Binary ZAP (0x82/0x83/0x84) over fail-closed Pure-PQ mTLS 1.3 (ML-KEM-1024 + ML-DSA)
//   - "zap://" / bare host:port / unix                      -> Pure Native Binary ZAP (0x82/0x83/0x84; strict Pure-PQ TLS 1.3 on TCP)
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
	case strings.HasPrefix(low, "zap-http://"), strings.HasPrefix(low, "zap+http://"), strings.HasPrefix(low, "zaphttp://"):
		return "http://forbidden", &http.Client{
			Timeout:   timeout,
			Transport: zappq.ErrorTransport{Err: fmt.Errorf("%w: %q", ErrZapHTTPForbidden, ep)},
		}
	case strings.HasPrefix(low, "zap+tls://"):
		err := fmt.Errorf("iam zap: non-pure-PQ endpoint %q refused: %w", ep, transport.ErrPurePQRequired)
		return "http://iam.invalid", &http.Client{Timeout: timeout, Transport: zappq.ErrorTransport{Err: err}}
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
	}

	netw := networkOf(ep)
	client = &http.Client{
		Timeout: timeout,
		Transport: &zapTransport{
			network: netw,
			addr:    ep,
			timeout: timeout,
			purePQ:  purePQ,
		},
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
		if _, err := os.Stat("/etc/hanzo/pq-tls/ca.crt"); err == nil {
			dir = "/etc/hanzo/pq-tls"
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
	cfg.SessionTicketsDisabled = true
	cfg.NextProtos = nil
	return transport.PurePQTLSConfig(cfg), nil
}

// networkOf reads the plumbing off the address shape: a filesystem path is a
// unix socket, anything else is host:port.
func networkOf(addr string) string {
	if strings.HasPrefix(addr, "/") || strings.HasPrefix(addr, "./") || strings.HasPrefix(addr, "@") {
		return "unix"
	}
	return "tcp"
}

// zapTransport carries a net/http request over Pure Native Binary PQ ZAP
// (0x82 OpRequest / 0x83 OpResponse / 0x84 StreamFrame, NextProtos nil).
type zapTransport struct {
	network string
	addr    string
	timeout time.Duration
	purePQ  bool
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
	var body []byte
	if r.Body != nil {
		var err error
		body, err = io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("iam: read request body: %w", err)
		}
	}

	method := r.Method
	if method == "" {
		method = http.MethodGet
	}
	target := r.URL.RequestURI()
	if target == "" {
		target = "/"
	}
	host := r.Host
	if host == "" && r.URL != nil {
		host = r.URL.Host
	}
	hdrs := make([]iamZAPHeaderPair, 0, len(r.Header)+1)
	if host != "" {
		hdrs = append(hdrs, iamZAPHeaderPair{Key: "Host", Value: host})
	}
	for name, values := range r.Header {
		ck := textproto.CanonicalMIMEHeaderKey(name)
		if ck == "Host" && host != "" {
			continue
		}
		for _, v := range values {
			hdrs = append(hdrs, iamZAPHeaderPair{Key: ck, Value: v})
		}
	}
	reqFrame := encodeIAMNativeOpRequest(method+" "+target, hdrs, body)

	conn, err := z.dial(r.Context())
	if err != nil {
		return nil, fmt.Errorf("iam: zap %s: %w", r.URL.Host, err)
	}
	defer conn.Close()

	if dl, ok := r.Context().Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else if z.timeout > 0 {
		_ = conn.SetDeadline(time.Now().Add(z.timeout))
	}

	if err := writeIAMZAPFrame(conn, reqFrame); err != nil {
		return nil, fmt.Errorf("iam: zap %s: %w", r.URL.Host, err)
	}

	br := bufio.NewReaderSize(conn, 16<<10)
	respFrame, err := readIAMZAPFrame(br)
	if err != nil {
		return nil, fmt.Errorf("iam: zap %s: %w", r.URL.Host, err)
	}
	status, edgeFlags, respHdrs, payload, err := decodeIAMNativeOpResponse(respFrame)
	if err != nil {
		return nil, fmt.Errorf("iam: zap %s: %w", r.URL.Host, err)
	}

	var respBody []byte
	if edgeFlags&iamZAPEdgeFlagStreaming != 0 {
		var buf bytes.Buffer
		if len(payload) > 0 {
			buf.Write(payload)
		}
		for {
			chunkFrame, rerr := readIAMZAPFrame(br)
			if rerr != nil {
				return nil, fmt.Errorf("iam: zap %s stream: %w", r.URL.Host, rerr)
			}
			flags, data, serr := decodeIAMNativeStreamFrame(chunkFrame)
			if serr != nil {
				return nil, fmt.Errorf("iam: zap %s stream: %w", r.URL.Host, serr)
			}
			if len(data) > 0 {
				buf.Write(data)
			}
			if flags&iamZAPStreamFlagEnd != 0 {
				break
			}
		}
		respBody = buf.Bytes()
	} else {
		respBody = append([]byte(nil), payload...)
	}

	if status == 0 {
		status = http.StatusOK
	}
	header := make(http.Header, len(respHdrs))
	for _, kv := range respHdrs {
		header.Add(textproto.CanonicalMIMEHeaderKey(kv.Key), kv.Value)
	}

	return &http.Response{
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		StatusCode:    status,
		Proto:         "ZAP/1.0",
		ProtoMajor:    1,
		ProtoMinor:    0,
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader(respBody)),
		ContentLength: int64(len(respBody)),
		Request:       r,
	}, nil
}

func writeIAMZAPFrame(w io.Writer, frame []byte) error {
	if len(frame) == 0 || uint32(len(frame)) > iamZAPMaxFrameSize {
		return fmt.Errorf("iam zap: invalid frame size %d", len(frame))
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(frame)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(frame)
	return err
}

func readIAMZAPFrame(r *bufio.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 || n > iamZAPMaxFrameSize {
		return nil, fmt.Errorf("iam zap: invalid frame size %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func encodeIAMZAPHeaders(headers []iamZAPHeaderPair) []byte {
	if len(headers) == 0 {
		return nil
	}
	count := len(headers)
	if count > 0xFFFF {
		count = 0xFFFF
	}
	dst := make([]byte, 0, 2+count*32)
	dst = binary.LittleEndian.AppendUint16(dst, uint16(count))
	for i := 0; i < count; i++ {
		k, v := headers[i].Key, headers[i].Value
		if len(k) > 0xFFFF {
			k = k[:0xFFFF]
		}
		if len(v) > 0xFFFF {
			v = v[:0xFFFF]
		}
		dst = binary.LittleEndian.AppendUint16(dst, uint16(len(k)))
		dst = append(dst, k...)
		dst = binary.LittleEndian.AppendUint16(dst, uint16(len(v)))
		dst = append(dst, v...)
	}
	return dst
}

func decodeIAMZAPHeaders(src []byte) ([]iamZAPHeaderPair, error) {
	if len(src) == 0 {
		return nil, nil
	}
	if len(src) < 2 {
		return nil, errors.New("iam zap: truncated binary headers")
	}
	count := int(binary.LittleEndian.Uint16(src[:2]))
	off := 2
	out := make([]iamZAPHeaderPair, 0, count)
	for i := 0; i < count; i++ {
		if off+2 > len(src) {
			return nil, errors.New("iam zap: truncated header key length")
		}
		kl := int(binary.LittleEndian.Uint16(src[off : off+2]))
		off += 2
		if off+kl+2 > len(src) {
			return nil, errors.New("iam zap: truncated header key")
		}
		k := string(src[off : off+kl])
		off += kl
		vl := int(binary.LittleEndian.Uint16(src[off : off+2]))
		off += 2
		if off+vl > len(src) {
			return nil, errors.New("iam zap: truncated header value")
		}
		v := string(src[off : off+vl])
		off += vl
		out = append(out, iamZAPHeaderPair{Key: k, Value: v})
	}
	return out, nil
}

func encodeIAMNativeOpRequest(opID string, hdrs []iamZAPHeaderPair, payload []byte) []byte {
	hdrBytes := encodeIAMZAPHeaders(hdrs)
	b := zaplib.NewBuilder(iamZAPOpReqSlotSize + len(opID) + len(hdrBytes) + len(payload) + 64)
	ob := b.StartObject(iamZAPOpReqSlotSize)
	ob.SetText(iamZAPOpReqOpID, opID)
	if len(hdrBytes) > 0 {
		ob.SetBytes(iamZAPOpReqHeaders, hdrBytes)
	}
	if len(payload) > 0 {
		ob.SetBytes(iamZAPOpReqPayload, payload)
	}
	ob.FinishAsRoot()
	return b.FinishWithFlags(iamZAPMsgOpRequest << 8)
}

func decodeIAMNativeOpRequest(raw []byte) (opID string, hdrs []iamZAPHeaderPair, payload []byte, err error) {
	msg, err := zaplib.Parse(raw)
	if err != nil {
		return "", nil, nil, err
	}
	if mt := msg.Flags() >> 8; mt != iamZAPMsgOpRequest {
		return "", nil, nil, fmt.Errorf("iam zap: unexpected message type 0x%02x", mt)
	}
	root := msg.Root()
	hdrs, err = decodeIAMZAPHeaders(root.Bytes(iamZAPOpReqHeaders))
	if err != nil {
		return "", nil, nil, err
	}
	return root.Text(iamZAPOpReqOpID), hdrs, root.Bytes(iamZAPOpReqPayload), nil
}

func encodeIAMNativeOpResponse(status uint32, hdrs []iamZAPHeaderPair, payload []byte) []byte {
	if status == 0 {
		status = http.StatusOK
	}
	hdrBytes := encodeIAMZAPHeaders(hdrs)
	b := zaplib.NewBuilder(iamZAPOpRespSlotSize + len(hdrBytes) + len(payload) + 64)
	ob := b.StartObject(iamZAPOpRespSlotSize)
	ob.SetUint32(iamZAPOpRespStatus, status)
	ob.SetUint32(iamZAPOpRespEdgeFlags, 0)
	if len(hdrBytes) > 0 {
		ob.SetBytes(iamZAPOpRespHeaders, hdrBytes)
	}
	if len(payload) > 0 {
		ob.SetBytes(iamZAPOpRespPayload, payload)
	}
	ob.FinishAsRoot()
	return b.FinishWithFlags(iamZAPMsgOpResponse << 8)
}

func decodeIAMNativeOpResponse(raw []byte) (status int, edgeFlags uint32, hdrs []iamZAPHeaderPair, payload []byte, err error) {
	msg, err := zaplib.Parse(raw)
	if err != nil {
		return 0, 0, nil, nil, err
	}
	if mt := msg.Flags() >> 8; mt != iamZAPMsgOpResponse {
		return 0, 0, nil, nil, fmt.Errorf("iam zap: unexpected message type 0x%02x", mt)
	}
	root := msg.Root()
	hdrs, err = decodeIAMZAPHeaders(root.Bytes(iamZAPOpRespHeaders))
	if err != nil {
		return 0, 0, nil, nil, err
	}
	return int(root.Uint32(iamZAPOpRespStatus)), root.Uint32(iamZAPOpRespEdgeFlags), hdrs, root.Bytes(iamZAPOpRespPayload), nil
}

func decodeIAMNativeStreamFrame(raw []byte) (flags uint32, data []byte, err error) {
	msg, err := zaplib.Parse(raw)
	if err != nil {
		return 0, nil, err
	}
	if mt := msg.Flags() >> 8; mt != iamZAPMsgStreamFrame {
		return 0, nil, fmt.Errorf("iam zap: unexpected message type 0x%02x", mt)
	}
	root := msg.Root()
	return root.Uint32(iamZAPSFFlags), root.Bytes(iamZAPSFData), nil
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
