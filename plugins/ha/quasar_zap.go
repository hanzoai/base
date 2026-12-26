// Copyright (c) 2026 Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package ha

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"zap-proto.io/go/rpc"
	"zap-proto.io/go/transport"
)

const (
	haZAPVersion        byte   = 1
	haZAPHeartbeatMeth  uint32 = 1
	haZAPSchemePQ              = "zap+pq://"
	haZAPSchemePure            = "zap+purepq://"
	haZAPMaxPayload            = 8192
)

// encodeHeartbeat encodes a Heartbeat into a compact zero-JSON binary ZAP
// payload: [1B version][2B BE nodeIDLen][nodeID][2B BE targetLen][target].
func encodeHeartbeat(h Heartbeat) ([]byte, error) {
	if len(h.NodeID) > 1024 || len(h.Target) > 4096 {
		return nil, fmt.Errorf("ha zap: heartbeat fields too large")
	}
	out := make([]byte, 1+2+len(h.NodeID)+2+len(h.Target))
	out[0] = haZAPVersion
	binary.BigEndian.PutUint16(out[1:3], uint16(len(h.NodeID)))
	off := 3 + copy(out[3:], h.NodeID)
	binary.BigEndian.PutUint16(out[off:off+2], uint16(len(h.Target)))
	copy(out[off+2:], h.Target)
	return out, nil
}

// decodeHeartbeat decodes a binary ZAP heartbeat payload produced by
// encodeHeartbeat.
func decodeHeartbeat(raw []byte) (Heartbeat, error) {
	if len(raw) < 5 || len(raw) > haZAPMaxPayload {
		return Heartbeat{}, fmt.Errorf("ha zap: invalid heartbeat length %d", len(raw))
	}
	if raw[0] != haZAPVersion {
		return Heartbeat{}, fmt.Errorf("ha zap: unsupported heartbeat version %d", raw[0])
	}
	idLen := int(binary.BigEndian.Uint16(raw[1:3]))
	if 3+idLen+2 > len(raw) {
		return Heartbeat{}, fmt.Errorf("ha zap: truncated nodeID")
	}
	nodeID := string(raw[3 : 3+idLen])
	off := 3 + idLen
	targetLen := int(binary.BigEndian.Uint16(raw[off : off+2]))
	if off+2+targetLen != len(raw) {
		return Heartbeat{}, fmt.Errorf("ha zap: truncated target")
	}
	target := string(raw[off+2 : off+2+targetLen])
	return Heartbeat{NodeID: nodeID, Target: target}, nil
}

func isZAPPeer(peer string) bool {
	low := strings.ToLower(strings.TrimSpace(peer))
	return strings.HasPrefix(low, haZAPSchemePQ) ||
		strings.HasPrefix(low, haZAPSchemePure) ||
		strings.HasPrefix(low, "zap+tls://") ||
		strings.HasPrefix(low, "zap://")
}

func parseZAPPeerAddr(peer string) (string, error) {
	s := strings.TrimSpace(peer)
	low := strings.ToLower(s)
	switch {
	case strings.HasPrefix(low, "zap://"):
		return "", fmt.Errorf("ha zap: plaintext peer %q refused: %w", s, transport.ErrPurePQRequired)
	case strings.HasPrefix(low, "zap+tls://"):
		return "", fmt.Errorf("ha zap: non-pure-PQ peer %q refused: %w", s, transport.ErrPurePQRequired)
	case strings.HasPrefix(low, haZAPSchemePure):
		return strings.TrimRight(s[len(haZAPSchemePure):], "/"), nil
	case strings.HasPrefix(low, haZAPSchemePQ):
		return strings.TrimRight(s[len(haZAPSchemePQ):], "/"), nil
	default:
		return s, nil
	}
}

func firstNonEmptyHAEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func loadPurePQHATLS(addr string, override *tls.Config, isServer bool) (*tls.Config, error) {
	var cfg *tls.Config
	if override != nil {
		cfg = override.Clone()
	} else {
		cfg = &tls.Config{}
	}

	certFile := firstNonEmptyHAEnv("HA_ZAP_TLS_CERT", "HANZO_ZAP_TLS_CERT")
	keyFile := firstNonEmptyHAEnv("HA_ZAP_TLS_KEY", "HANZO_ZAP_TLS_KEY")
	caFile := firstNonEmptyHAEnv("HA_ZAP_TLS_CA", "HANZO_ZAP_TLS_CA")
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
			return nil, fmt.Errorf("ha zap: read CA %s: %w", caFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("ha zap: no valid certs in CA %s", caFile)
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
			return nil, fmt.Errorf("%w: ha zap requires both cert and key", transport.ErrPurePQRequired)
		}
		pair, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("ha zap: load keypair: %w", err)
		}
		cfg.Certificates = []tls.Certificate{pair}
	}

	if isServer {
		if len(cfg.Certificates) == 0 || cfg.ClientCAs == nil {
			return nil, fmt.Errorf("%w: ha zap server requires Pure-PQ mTLS cert, key, and CA", transport.ErrPurePQRequired)
		}
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
	} else {
		if len(cfg.Certificates) == 0 || cfg.RootCAs == nil {
			return nil, fmt.Errorf("%w: ha zap client requires Pure-PQ mTLS cert, key, and CA", transport.ErrPurePQRequired)
		}
		if cfg.ServerName == "" {
			if sn := firstNonEmptyHAEnv("HA_ZAP_TLS_SERVER_NAME", "HANZO_ZAP_TLS_SERVER_NAME"); sn != "" {
				cfg.ServerName = sn
			} else if host, _, err := net.SplitHostPort(addr); err == nil && host != "" {
				cfg.ServerName = host
			}
		}
	}

	for i := range cfg.Certificates {
		for j, der := range cfg.Certificates[i].Certificate {
			parsed, err := x509.ParseCertificate(der)
			if err != nil || !transport.IsPQCert(parsed) {
				return nil, fmt.Errorf("%w: ha zap cert[%d][%d] must be FIPS 204 ML-DSA", transport.ErrPurePQRequired, i, j)
			}
		}
	}
	cfg.SessionTicketsDisabled = true
	return transport.PurePQTLSConfig(cfg), nil
}

// ListenZAP starts a native Pure-PQ mTLS 1.3 binary ZAP heartbeat listener for
// this QuasarWriter, eliminating JSON-over-HTTP /_ha/heartbeat exchanges.
func (w *QuasarWriter) ListenZAP(addr string, tlsOverride *tls.Config) (*transport.Server, error) {
	tlsCfg, err := loadPurePQHATLS(addr, tlsOverride, true)
	if err != nil {
		return nil, err
	}
	srv, err := transport.ListenPurePQ("tcp", addr, tlsCfg, func(envelope []byte) ([]byte, error) {
		call, err := rpc.ParseRequest(envelope)
		if err != nil {
			return nil, err
		}
		if call.Method != haZAPHeartbeatMeth {
			return rpc.BuildResponse(rpc.StatusNotFound, call.PromiseID, []byte("unknown method")), nil
		}
		in, err := decodeHeartbeat(call.Payload)
		if err != nil {
			return rpc.BuildResponse(rpc.StatusBadRequest, call.PromiseID, []byte(err.Error())), nil
		}
		w.Ingest(in)
		out, err := encodeHeartbeat(w.SelfHeartbeat())
		if err != nil {
			return rpc.BuildResponse(rpc.StatusInternal, call.PromiseID, []byte(err.Error())), nil
		}
		return rpc.BuildResponse(rpc.StatusOK, call.PromiseID, out), nil
	})
	if err != nil {
		return nil, err
	}
	w.zapMu.Lock()
	w.zapSrv = srv
	w.zapMu.Unlock()
	return srv, nil
}

func (w *QuasarWriter) getZAPPeerConn(ctx context.Context, addr string) (transport.Conn, error) {
	w.zapMu.Lock()
	if w.zapConns == nil {
		w.zapConns = make(map[string]transport.Conn)
	}
	if c, ok := w.zapConns[addr]; ok && c != nil {
		w.zapMu.Unlock()
		return c, nil
	}
	override := w.cfg.ZAPTLSConfig
	w.zapMu.Unlock()

	tlsCfg, err := loadPurePQHATLS(addr, override, false)
	if err != nil {
		return nil, err
	}
	c, err := transport.DialContextPurePQ(ctx, "tcp", addr, tlsCfg)
	if err != nil {
		return nil, err
	}
	w.zapMu.Lock()
	if existing, ok := w.zapConns[addr]; ok && existing != nil {
		w.zapMu.Unlock()
		_ = c.Close()
		return existing, nil
	}
	w.zapConns[addr] = c
	w.zapMu.Unlock()
	return c, nil
}

func (w *QuasarWriter) dropZAPPeerConn(addr string, bad transport.Conn) {
	w.zapMu.Lock()
	if cur, ok := w.zapConns[addr]; ok && cur == bad {
		delete(w.zapConns, addr)
	}
	w.zapMu.Unlock()
	if bad != nil {
		_ = bad.Close()
	}
}

func (w *QuasarWriter) closeZAP() {
	w.zapMu.Lock()
	srv := w.zapSrv
	w.zapSrv = nil
	conns := w.zapConns
	w.zapConns = nil
	w.zapMu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
	for _, c := range conns {
		if c != nil {
			_ = c.Close()
		}
	}
}

func (w *QuasarWriter) beatZAP(peer string) error {
	addr, err := parseZAPPeerAddr(peer)
	if err != nil {
		return err
	}
	reqBytes, err := encodeHeartbeat(w.SelfHeartbeat())
	if err != nil {
		return err
	}
	timeout := w.cfg.HeartbeatInterval
	if timeout <= 0 {
		timeout = 500 * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	for attempt := 0; attempt < 2; attempt++ {
		c, err := w.getZAPPeerConn(ctx, addr)
		if err != nil {
			return err
		}
		resp, err := c.Call(rpc.BuildRequest(rpc.Call{
			Method:    haZAPHeartbeatMeth,
			PromiseID: c.NextPromiseID(),
			Target:    rpc.NoTarget,
			Payload:   reqBytes,
		}))
		if err != nil {
			w.dropZAPPeerConn(addr, c)
			if attempt == 0 && ctx.Err() == nil && !errors.Is(err, transport.ErrPurePQRequired) {
				continue
			}
			return err
		}
		if resp.Status != rpc.StatusOK {
			return fmt.Errorf("ha zap: heartbeat status %d: %s", resp.Status, string(resp.Body))
		}
		reply, err := decodeHeartbeat(resp.Body)
		if err != nil {
			w.dropZAPPeerConn(addr, c)
			return err
		}
		w.Ingest(reply)
		return nil
	}
	return fmt.Errorf("ha zap: heartbeat retry exhausted for %s", addr)
}
