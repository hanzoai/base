// Copyright (c) 2026 Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: MIT

// Package zappq provides shared fail-closed Pure-PQ mTLS 1.3 ZAP transport
// helpers (ML-KEM-1024 + FIPS 204 ML-DSA) and the canonical Pure Native Binary
// PQ ZAP wire codec (0x82 OpRequest / 0x83 OpResponse / 0x84 StreamFrame,
// NextProtos nil) for internal Hanzo Base clients.
//
// Wire layout is byte-for-byte identical to hanzoai/cloud
// (sdk/zt/zap_transport.go, sdk/plane/zap_stream_server.go).
//
// Supported schemes:
//   - "zap://"                                           -> canonical Pure Native Binary ZAP over fail-closed Pure-PQ mTLS 1.3 (ML-KEM-1024 + FIPS 204 ML-DSA-65, NextProtos nil — NEVER plaintext)
//   - "zap+pq://" / "zap+purepq://" / "zap+native+pq://" -> Pure Native Binary ZAP over fail-closed Pure-PQ mTLS 1.3 (fleet-cutover aliases)
//   - "unix://" / local socket path                      -> local loopback UDS IPC
//   - "zap-http://" / "zap+http://" / "zaphttp://"       -> refused fail-closed (ErrZapHTTPForbidden)
//   - "zap+tls://"                                       -> refused fail-closed (transport.ErrPurePQRequired)
//   - "http://" / "https://"                             -> standard net/http (unchanged)
package zappq

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	zaplib "lux.network/zap"
	"zap-proto.io/go/transport"
)

const (
	// DefaultPort is the canonical ZAP port assumed when a zap:// (or
	// fleet-cutover alias) authority omits an explicit :port, just like
	// https:// defaults to :443.
	DefaultPort = "9999"

	SchemeZAP      = "zap://"
	SchemePQ       = "zap+pq://"
	SchemePurePQ   = "zap+purepq://"
	SchemeNativePQ = "zap+native+pq://"
	SchemeTLS      = "zap+tls://"
	SchemeUnix     = "unix://"

	// Native zero-copy binary PQ ZAP wire message types (upper byte of ZAP flags).
	MsgTypeOpRequest   uint16 = 0x82
	MsgTypeOpResponse  uint16 = 0x83
	MsgTypeStreamFrame uint16 = 0x84

	// Edge decision flags carried natively in OpRequest / OpResponse.
	EdgeFlagStreaming uint32 = 1 << 2

	// StreamFrame flags for incremental chunked/SSE binary ZAP streaming.
	StreamFlagData   uint32 = 1 << 0
	StreamFlagEnd    uint32 = 1 << 1
	StreamFlagCancel uint32 = 1 << 2
	StreamFlagSSE    uint32 = 1 << 3

	// DefaultMaxFrameSize bounds a single native binary ZAP frame (64 MiB).
	DefaultMaxFrameSize uint32 = 64 << 20

	// Fixed aligned offsets for OpRequest / OpResponse / StreamFrame in lux.network/zap.
	opReqIsAdmin     = 0
	opReqEdgeFlags   = 4
	opReqPermissions = 8
	opReqOpID        = 16
	opReqTenantID    = 24
	opReqUserID      = 32
	opReqStreamID    = 40
	opReqHeaders     = 48
	opReqPayload     = 56
	opReqSlotSize    = 64

	opRespStatus    = 0
	opRespEdgeFlags = 4
	opRespHeaders   = 8
	opRespPayload   = 16
	opRespSlotSize  = 24

	sfSeq      = 0
	sfFlags    = 8
	sfStreamID = 16
	sfData     = 24
	sfSlotSize = 32
)

// ErrZapHTTPForbidden is returned fail-closed whenever a legacy ZAP-HTTP/1.0
// scheme (zap-http://, zap+http://, zaphttp://) is configured.
var ErrZapHTTPForbidden = errors.New("zappq: legacy ZAP-HTTP/1.0 scheme is forbidden; use Pure Native Binary PQ ZAP (zap://)")

// HeaderPair is a single binary-framed header key/value pair.
type HeaderPair struct {
	Key   string
	Value string
}

// IsZapHTTPScheme reports whether raw uses a forbidden legacy ZAP-HTTP/1.0 scheme.
func IsZapHTTPScheme(raw string) bool {
	low := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(low, "zap-http://") ||
		strings.HasPrefix(low, "zap+http://") ||
		strings.HasPrefix(low, "zaphttp://") ||
		strings.HasPrefix(low, "zap-http+pq://") ||
		strings.HasPrefix(low, "zap+http+pq://") ||
		strings.HasPrefix(low, "zaphttp+pq://")
}

// EnvRequirePQ reports whether HANZO_ZAP_REQUIRE_PQ requests Pure-PQ mTLS 1.3
// upgrade for bare host:port endpoints.
func EnvRequirePQ() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("HANZO_ZAP_REQUIRE_PQ")))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

// IsZAPEndpoint reports whether raw begins with any zap*:// scheme.
func IsZAPEndpoint(raw string) bool {
	low := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(low, SchemeZAP) ||
		strings.HasPrefix(low, SchemeNativePQ) ||
		strings.HasPrefix(low, SchemePQ) ||
		strings.HasPrefix(low, SchemePurePQ) ||
		strings.HasPrefix(low, SchemeTLS) ||
		IsZapHTTPScheme(low)
}

// IsPurePQEndpoint reports whether raw selects Pure-PQ ZAP.
// zap:// is the canonical primary Pure-PQ scheme; zap+pq://, zap+purepq://,
// and zap+native+pq:// are accepted aliases during fleet cutover.
func IsPurePQEndpoint(raw string) bool {
	low := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(low, SchemeZAP) ||
		strings.HasPrefix(low, SchemeNativePQ) ||
		strings.HasPrefix(low, SchemePQ) ||
		strings.HasPrefix(low, SchemePurePQ)
}

// NetworkOf returns "unix" for filesystem socket paths and "tcp" otherwise.
func NetworkOf(addr string) string {
	if strings.HasPrefix(addr, "/") || strings.HasPrefix(addr, "./") || strings.HasPrefix(addr, "@") {
		return "unix"
	}
	return "tcp"
}

// WithDefaultPort appends DefaultPort ("9999") to a TCP authority that omits
// an explicit :port (just like https:// defaults to :443). Explicit ports,
// empty strings, and Unix socket paths are returned unchanged.
func WithDefaultPort(addr string) string {
	s := strings.TrimSpace(addr)
	if s == "" || NetworkOf(s) == "unix" {
		return s
	}
	if host, port, err := net.SplitHostPort(s); err == nil {
		if port != "" {
			return s
		}
		if host != "" {
			return net.JoinHostPort(host, DefaultPort)
		}
		return s
	}
	// Strip brackets around a port-less IPv6 literal (e.g. "[::1]") so
	// net.JoinHostPort does not double-bracket it.
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		s = s[1 : len(s)-1]
	}
	return net.JoinHostPort(s, DefaultPort)
}

// ParseAddr parses a ZAP endpoint (optionally carrying a path suffix) into the
// dial authority, optional path suffix, and whether Pure-PQ mTLS 1.3 is required.
//
// "zap://" is the canonical primary Pure-PQ scheme and unconditionally sets
// purePQ = true (fail-closed ML-KEM-1024 + FIPS 204 ML-DSA-65, NextProtos nil —
// never plaintext). Fleet-cutover aliases "zap+pq://", "zap+purepq://", and
// "zap+native+pq://" also set purePQ = true. TCP authorities without an
// explicit :port default to DefaultPort ("9999"); explicit ports are preserved.
// Only explicit local UDS ("unix://..." or a bare filesystem socket path) uses
// local IPC without TLS.
// Legacy ZAP-HTTP/1.0 schemes are always refused with ErrZapHTTPForbidden.
// "zap+tls://" is always refused with transport.ErrPurePQRequired.
func ParseAddr(raw string, strictPQ bool) (addr, suffix string, purePQ bool, err error) {
	s := strings.TrimSpace(raw)
	low := strings.ToLower(s)
	switch {
	case IsZapHTTPScheme(low):
		return "", "", true, fmt.Errorf("%w: %q", ErrZapHTTPForbidden, s)
	case strings.HasPrefix(low, SchemeTLS):
		return "", "", true, fmt.Errorf("zappq: non-pure-PQ endpoint %q refused: %w", s, transport.ErrPurePQRequired)
	case strings.HasPrefix(low, SchemeUnix):
		s = s[len(SchemeUnix):]
		if NetworkOf(s) != "unix" {
			return "", "", false, fmt.Errorf("zappq: invalid unix socket path in %q", raw)
		}
		return s, "", false, nil
	case strings.HasPrefix(low, SchemeZAP):
		s = s[len(SchemeZAP):]
		purePQ = true
	case strings.HasPrefix(low, SchemeNativePQ):
		s = s[len(SchemeNativePQ):]
		purePQ = true
	case strings.HasPrefix(low, SchemePurePQ):
		s = s[len(SchemePurePQ):]
		purePQ = true
	case strings.HasPrefix(low, SchemePQ):
		s = s[len(SchemePQ):]
		purePQ = true
	default:
		if NetworkOf(s) == "tcp" && (strictPQ || EnvRequirePQ()) {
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

	// Split optional path/query suffix from authority (host[:port]/v1/...).
	if idx := strings.IndexByte(s, '/'); idx >= 0 {
		suffix = strings.TrimRight(s[idx:], "/")
		s = s[:idx]
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", "", purePQ, fmt.Errorf("zappq: missing host:port in %q", raw)
	}
	s = WithDefaultPort(s)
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

// ParsePurePQCAPool parses a PEM CA bundle and enforces that every certificate
// uses FIPS 204 ML-DSA (rejecting classical ECDSA/P-256, RSA, and Ed25519 CAs).
func ParsePurePQCAPool(caPEM []byte) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	rest := caPEM
	found := 0
	for len(rest) > 0 {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		parsed, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%w: zappq: parse CA cert[%d]: %v", transport.ErrPurePQRequired, found, err)
		}
		if !transport.IsPQCert(parsed) {
			return nil, fmt.Errorf("%w: zappq: CA cert[%d] uses %v/%v, want FIPS 204 ML-DSA",
				transport.ErrPurePQRequired, found, parsed.PublicKeyAlgorithm, parsed.SignatureAlgorithm)
		}
		pool.AddCert(parsed)
		found++
	}
	if found == 0 {
		return nil, fmt.Errorf("%w: zappq: CA bundle contains no certificates", transport.ErrPurePQRequired)
	}
	return pool, nil
}

// HardenPurePQTLS pins cfg to strict Pure-PQ TLS 1.3 (MinVersion == MaxVersion
// == TLS 1.3, CurvePreferences == [MLKEM1024], NextProtos == nil,
// SessionTicketsDisabled == true) and wraps it with transport.PurePQTLSConfig.
func HardenPurePQTLS(cfg *tls.Config) *tls.Config {
	c := cfg
	if c == nil {
		c = &tls.Config{}
	}
	c.MinVersion = tls.VersionTLS13
	c.MaxVersion = tls.VersionTLS13
	c.CurvePreferences = []tls.CurveID{tls.MLKEM1024}
	c.SessionTicketsDisabled = true
	c.NextProtos = nil
	out := transport.PurePQTLSConfig(c)
	out.MinVersion = tls.VersionTLS13
	out.MaxVersion = tls.VersionTLS13
	out.CurvePreferences = []tls.CurveID{tls.MLKEM1024}
	out.SessionTicketsDisabled = true
	out.NextProtos = nil
	return out
}

// LoadTLSConfig builds a fail-closed Pure-PQ mTLS 1.3 *tls.Config (ML-KEM-1024 +
// FIPS 204 ML-DSA, NextProtos nil) from <envPrefix>_ZAP_TLS_{CERT,KEY,CA},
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
		pool, err := ParsePurePQCAPool(pemBytes)
		if err != nil {
			return nil, err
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
	return HardenPurePQTLS(cfg), nil
}

func envHint(prefix string) string {
	if p := strings.TrimSpace(prefix); p != "" {
		return strings.ToUpper(p) + "_ZAP_TLS_{CERT,KEY,CA}"
	}
	return "HANZO_ZAP_TLS_{CERT,KEY,CA}"
}

// DialTLS returns a dialer that establishes a fail-closed Pure-PQ mTLS 1.3
// connection (NextProtos nil) and verifies transport.VerifyPurePQTLSState
// before returning.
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
}

// EncodeHeadersBinary packs headers as [u16 count][u16 klen][key][u16 vlen][val]...
// using little-endian uint16 lengths (byte-identical to sdk/zt/zap_transport.go).
func EncodeHeadersBinary(pairs []HeaderPair) []byte {
	if len(pairs) == 0 {
		return nil
	}
	n := len(pairs)
	if n > 0xffff {
		n = 0xffff
	}
	dst := make([]byte, 0, 2+n*32)
	dst = binary.LittleEndian.AppendUint16(dst, uint16(n))
	for i := 0; i < n; i++ {
		k, v := pairs[i].Key, pairs[i].Value
		if len(k) > 0xffff {
			k = k[:0xffff]
		}
		if len(v) > 0xffff {
			v = v[:0xffff]
		}
		dst = binary.LittleEndian.AppendUint16(dst, uint16(len(k)))
		dst = append(dst, k...)
		dst = binary.LittleEndian.AppendUint16(dst, uint16(len(v)))
		dst = append(dst, v...)
	}
	return dst
}

// DecodeHeadersBinary unpacks a binary header buffer produced by EncodeHeadersBinary.
func DecodeHeadersBinary(src []byte) ([]HeaderPair, error) {
	if len(src) == 0 {
		return nil, nil
	}
	if len(src) < 2 {
		return nil, errors.New("zappq: truncated binary headers count")
	}
	count := int(binary.LittleEndian.Uint16(src[:2]))
	off := 2
	out := make([]HeaderPair, 0, count)
	for i := 0; i < count; i++ {
		if off+2 > len(src) {
			return nil, errors.New("zappq: truncated header key length")
		}
		kl := int(binary.LittleEndian.Uint16(src[off : off+2]))
		off += 2
		if off+kl+2 > len(src) {
			return nil, errors.New("zappq: truncated header key")
		}
		k := string(src[off : off+kl])
		off += kl
		vl := int(binary.LittleEndian.Uint16(src[off : off+2]))
		off += 2
		if off+vl > len(src) {
			return nil, errors.New("zappq: truncated header value")
		}
		v := string(src[off : off+vl])
		off += vl
		out = append(out, HeaderPair{Key: k, Value: v})
	}
	return out, nil
}

// EncodeOpRequest encodes a typed binary OpRequest (0x82) message.
func EncodeOpRequest(opID string, edgeFlags uint32, streamID string, hdrs []HeaderPair, payload []byte) []byte {
	hdrBytes := EncodeHeadersBinary(hdrs)
	b := zaplib.NewBuilder(opReqSlotSize + len(opID) + len(streamID) + len(hdrBytes) + len(payload) + 64)
	ob := b.StartObject(opReqSlotSize)
	ob.SetUint32(opReqEdgeFlags, edgeFlags)
	ob.SetText(opReqOpID, opID)
	if streamID != "" {
		ob.SetText(opReqStreamID, streamID)
	}
	if len(hdrBytes) > 0 {
		ob.SetBytes(opReqHeaders, hdrBytes)
	}
	if len(payload) > 0 {
		ob.SetBytes(opReqPayload, payload)
	}
	ob.FinishAsRoot()
	return b.FinishWithFlags(MsgTypeOpRequest << 8)
}

// DecodeOpRequest decodes a raw lux.network/zap OpRequest (0x82) message.
func DecodeOpRequest(raw []byte) (opID string, edgeFlags uint32, streamID string, hdrs []HeaderPair, payload []byte, err error) {
	msg, err := zaplib.Parse(raw)
	if err != nil {
		return "", 0, "", nil, nil, err
	}
	if mt := msg.Flags() >> 8; mt != MsgTypeOpRequest {
		return "", 0, "", nil, nil, fmt.Errorf("zappq: unexpected message type 0x%02x, want 0x%02x", mt, MsgTypeOpRequest)
	}
	root := msg.Root()
	hdrs, err = DecodeHeadersBinary(root.Bytes(opReqHeaders))
	if err != nil {
		return "", 0, "", nil, nil, err
	}
	return root.Text(opReqOpID), root.Uint32(opReqEdgeFlags), root.Text(opReqStreamID), hdrs, root.Bytes(opReqPayload), nil
}

// EncodeOpResponse encodes a typed binary OpResponse (0x83) message.
func EncodeOpResponse(status, edgeFlags uint32, hdrs []HeaderPair, payload []byte) []byte {
	if status == 0 {
		status = http.StatusOK
	}
	hdrBytes := EncodeHeadersBinary(hdrs)
	b := zaplib.NewBuilder(opRespSlotSize + len(hdrBytes) + len(payload) + 64)
	ob := b.StartObject(opRespSlotSize)
	ob.SetUint32(opRespStatus, status)
	ob.SetUint32(opRespEdgeFlags, edgeFlags)
	if len(hdrBytes) > 0 {
		ob.SetBytes(opRespHeaders, hdrBytes)
	}
	if len(payload) > 0 {
		ob.SetBytes(opRespPayload, payload)
	}
	ob.FinishAsRoot()
	return b.FinishWithFlags(MsgTypeOpResponse << 8)
}

// DecodeOpResponse decodes a raw lux.network/zap OpResponse (0x83) message.
func DecodeOpResponse(raw []byte) (status int, edgeFlags uint32, hdrs []HeaderPair, payload []byte, err error) {
	msg, err := zaplib.Parse(raw)
	if err != nil {
		return 0, 0, nil, nil, err
	}
	if mt := msg.Flags() >> 8; mt != MsgTypeOpResponse {
		return 0, 0, nil, nil, fmt.Errorf("zappq: unexpected message type 0x%02x, want 0x%02x", mt, MsgTypeOpResponse)
	}
	root := msg.Root()
	hdrs, err = DecodeHeadersBinary(root.Bytes(opRespHeaders))
	if err != nil {
		return 0, 0, nil, nil, err
	}
	return int(root.Uint32(opRespStatus)), root.Uint32(opRespEdgeFlags), hdrs, root.Bytes(opRespPayload), nil
}

// EncodeStreamFrame encodes a typed binary StreamFrame (0x84) message.
func EncodeStreamFrame(streamID string, seq uint64, flags uint32, data []byte) []byte {
	b := zaplib.NewBuilder(sfSlotSize + len(streamID) + len(data) + 32)
	ob := b.StartObject(sfSlotSize)
	ob.SetUint64(sfSeq, seq)
	ob.SetUint32(sfFlags, flags)
	if streamID != "" {
		ob.SetText(sfStreamID, streamID)
	}
	if len(data) > 0 {
		ob.SetBytes(sfData, data)
	}
	ob.FinishAsRoot()
	return b.FinishWithFlags(MsgTypeStreamFrame << 8)
}

// DecodeStreamFrame decodes a raw lux.network/zap StreamFrame (0x84) message.
func DecodeStreamFrame(raw []byte) (streamID string, seq uint64, flags uint32, data []byte, err error) {
	msg, err := zaplib.Parse(raw)
	if err != nil {
		return "", 0, 0, nil, err
	}
	if mt := msg.Flags() >> 8; mt != MsgTypeStreamFrame {
		return "", 0, 0, nil, fmt.Errorf("zappq: unexpected message type 0x%02x, want 0x%02x", mt, MsgTypeStreamFrame)
	}
	root := msg.Root()
	return root.Text(sfStreamID), root.Uint64(sfSeq), root.Uint32(sfFlags), root.Bytes(sfData), nil
}

// WriteFrame writes [4-byte big-endian uint32 len][frame] in a single write.
func WriteFrame(w io.Writer, frame []byte) error {
	if len(frame) == 0 || uint64(len(frame)) > uint64(DefaultMaxFrameSize) {
		return fmt.Errorf("zappq: invalid outgoing frame size %d", len(frame))
	}
	buf := make([]byte, 4+len(frame))
	binary.BigEndian.PutUint32(buf[:4], uint32(len(frame)))
	copy(buf[4:], frame)
	_, err := w.Write(buf)
	return err
}

// ReadFrame reads one [4-byte big-endian uint32 len][frame] frame from r.
func ReadFrame(r *bufio.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 || n > DefaultMaxFrameSize {
		return nil, fmt.Errorf("zappq: invalid incoming frame size %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// Transport bridges net/http requests over Pure Native Binary PQ ZAP
// (0x82 OpRequest / 0x83 OpResponse / 0x84 StreamFrame, NextProtos nil).
type Transport struct {
	network   string
	addr      string
	timeout   time.Duration
	purePQ    bool
	dialFn    func(ctx context.Context) (net.Conn, error)
	streamSeq atomic.Uint64
}

// NewTransport constructs a Pure Native Binary ZAP Transport using dialFn.
func NewTransport(network, addr string, timeout time.Duration, purePQ bool, dialFn func(ctx context.Context) (net.Conn, error)) *Transport {
	return &Transport{
		network: network,
		addr:    addr,
		timeout: timeout,
		purePQ:  purePQ,
		dialFn:  dialFn,
	}
}

// PurePQ reports whether this transport enforces Pure-PQ mTLS 1.3.
func (z *Transport) PurePQ() bool { return z != nil && z.purePQ }

// RoundTrip implements http.RoundTripper over Pure Native Binary PQ ZAP.
func (z *Transport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r == nil || r.URL == nil {
		return nil, errors.New("zappq: nil request or URL")
	}
	ctx := r.Context()
	if err := ctx.Err(); err != nil {
		return nil, context.Cause(ctx)
	}

	var body []byte
	if r.Body != nil && r.Body != http.NoBody {
		maxBody := int64(DefaultMaxFrameSize)
		b, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
		_ = r.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("zappq: read request body: %w", err)
		}
		if int64(len(b)) > maxBody {
			return nil, fmt.Errorf("zappq: request body exceeds max=%d", maxBody)
		}
		body = b
	}

	method := r.Method
	if method == "" {
		method = http.MethodGet
	}
	target := r.URL.RequestURI()
	if target == "" {
		target = "/"
	}

	var reqEdgeFlags uint32
	var streamID string
	if strings.Contains(r.Header.Get("Accept"), "text/event-stream") ||
		strings.Contains(r.URL.RawQuery, "stream=true") {
		reqEdgeFlags |= EdgeFlagStreaming
		streamID = "s-" + strconv.FormatUint(z.streamSeq.Add(1), 10)
	}

	host := r.Host
	if host == "" {
		host = r.URL.Host
	}
	if host == "" {
		host = z.addr
	}
	hdrs := make([]HeaderPair, 0, len(r.Header)+1)
	if host != "" {
		hdrs = append(hdrs, HeaderPair{Key: "Host", Value: host})
	}
	for name, values := range r.Header {
		ck := textproto.CanonicalMIMEHeaderKey(name)
		if ck == "Host" && host != "" {
			continue
		}
		for _, v := range values {
			hdrs = append(hdrs, HeaderPair{Key: ck, Value: v})
		}
	}

	reqFrame := EncodeOpRequest(method+" "+target, reqEdgeFlags, streamID, hdrs, body)

	conn, err := z.dialFn(ctx)
	if err != nil {
		return nil, fmt.Errorf("zappq: zap %s: %w", r.URL.Host, err)
	}

	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	abort := func(err error) (*http.Response, error) {
		stop()
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		return nil, err
	}

	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else if z.timeout > 0 {
		_ = conn.SetDeadline(time.Now().Add(z.timeout))
	}

	if err := WriteFrame(conn, reqFrame); err != nil {
		return abort(fmt.Errorf("zappq: zap %s: %w", r.URL.Host, err))
	}

	br := bufio.NewReaderSize(conn, 16<<10)
	respFrame, err := ReadFrame(br)
	if err != nil {
		return abort(fmt.Errorf("zappq: zap %s: %w", r.URL.Host, err))
	}
	status, edgeFlags, respHdrs, payload, err := DecodeOpResponse(respFrame)
	if err != nil {
		return abort(fmt.Errorf("zappq: zap %s: %w", r.URL.Host, err))
	}
	if status == 0 {
		status = http.StatusOK
	}

	header := make(http.Header, len(respHdrs))
	for _, kv := range respHdrs {
		header.Add(textproto.CanonicalMIMEHeaderKey(kv.Key), kv.Value)
	}

	if edgeFlags&EdgeFlagStreaming != 0 {
		sb := &nativeStreamBody{
			conn:    conn,
			br:      br,
			ctx:     ctx,
			stop:    stop,
			pending: append([]byte(nil), payload...),
		}
		return &http.Response{
			Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
			StatusCode:    status,
			Proto:         "ZAP/1.0",
			ProtoMajor:    1,
			ProtoMinor:    0,
			Header:        header,
			Body:          sb,
			ContentLength: -1,
			Request:       r,
		}, nil
	}

	respBody := append([]byte(nil), payload...)
	if !stop() {
		_ = conn.Close()
		return nil, context.Cause(ctx)
	}
	_ = conn.Close()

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

type nativeStreamBody struct {
	conn    net.Conn
	br      *bufio.Reader
	ctx     context.Context
	stop    func() bool
	pending []byte
	eof     bool
	closed  bool
	mu      sync.Mutex
}

func (b *nativeStreamBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if len(b.pending) > 0 {
		n := copy(p, b.pending)
		b.pending = b.pending[n:]
		return n, nil
	}
	if b.eof {
		return 0, io.EOF
	}
	if b.closed {
		return 0, io.ErrClosedPipe
	}
	if err := b.ctx.Err(); err != nil {
		b.closeLocked()
		return 0, context.Cause(b.ctx)
	}

	for {
		raw, err := ReadFrame(b.br)
		if err != nil {
			b.closeLocked()
			if b.ctx.Err() != nil {
				return 0, context.Cause(b.ctx)
			}
			return 0, err
		}
		_, _, flags, data, err := DecodeStreamFrame(raw)
		if err != nil {
			b.closeLocked()
			return 0, err
		}
		if flags&StreamFlagCancel != 0 {
			b.closeLocked()
			return 0, context.Canceled
		}
		if len(data) > 0 {
			n := copy(p, data)
			if n < len(data) {
				b.pending = append(b.pending[:0], data[n:]...)
			}
			if flags&StreamFlagEnd != 0 {
				b.eof = true
				b.closeConnLocked()
			}
			return n, nil
		}
		if flags&StreamFlagEnd != 0 {
			b.eof = true
			b.closeConnLocked()
			return 0, io.EOF
		}
	}
}

func (b *nativeStreamBody) closeConnLocked() {
	if b.stop != nil {
		b.stop()
		b.stop = nil
	}
	if b.conn != nil {
		_ = b.conn.Close()
		b.conn = nil
	}
}

func (b *nativeStreamBody) closeLocked() {
	b.closed = true
	b.eof = true
	b.closeConnLocked()
}

func (b *nativeStreamBody) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil
	}
	b.closeLocked()
	return nil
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
// http:// / https://) or Pure Native Binary PQ ZAP (0x82/0x83/0x84, NextProtos
// nil) for zap:// (canonical), zap+pq://, zap+purepq://, zap+native+pq://, or
// bare TCP addresses, and local UDS IPC for unix:// or bare socket paths.
//
// Legacy zap-http:// / zap+http:// / zaphttp:// are refused fail-closed with
// ErrZapHTTPForbidden. Non-Pure-PQ zap+tls:// is always refused with
// transport.ErrPurePQRequired. zap:// unconditionally enforces fail-closed
// Pure-PQ mTLS 1.3 (ML-KEM-1024 + FIPS 204 ML-DSA-65, NextProtos nil).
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
	var dialFn func(ctx context.Context) (net.Conn, error)
	if pq && netw != "unix" {
		tlsDial := DialTLS(addr, nil, envPrefix)
		dialFn = func(ctx context.Context) (net.Conn, error) {
			return tlsDial(ctx, netw, addr)
		}
	} else {
		dialTimeout := timeout
		if dialTimeout <= 0 {
			dialTimeout = 10 * time.Second
		}
		dialFn = func(ctx context.Context) (net.Conn, error) {
			d := &net.Dialer{Timeout: dialTimeout}
			return d.DialContext(ctx, netw, addr)
		}
	}

	client = &http.Client{
		Timeout:   timeout,
		Transport: NewTransport(netw, addr, timeout, pq, dialFn),
	}
	if netw == "unix" {
		return "http://zap" + suffix, client, true, pq, nil
	}
	return "http://" + addr + suffix, client, true, pq, nil
}
