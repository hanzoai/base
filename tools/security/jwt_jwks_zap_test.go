package security

import (
	"context"
	"errors"
	"testing"
	"time"

	"zap-proto.io/go/transport"
)

func TestJWKSCacheFailClosedOnZAPEndpoints(t *testing.T) {
	t.Setenv("HANZO_PQ_TLS_DIR", "")
	t.Setenv("HANZO_ZAP_TLS_CERT", "")
	t.Setenv("HANZO_ZAP_TLS_KEY", "")
	t.Setenv("HANZO_ZAP_TLS_CA", "")
	t.Setenv("IAM_ZAP_TLS_CERT", "")
	t.Setenv("IAM_ZAP_TLS_KEY", "")
	t.Setenv("IAM_ZAP_TLS_CA", "")

	c := NewJWKSCache(time.Minute)
	for _, ep := range []string{
		"zap://127.0.0.1:9653/v1/iam/.well-known/jwks",
		"zap+tls://127.0.0.1:9653/v1/iam/.well-known/jwks",
		"zap+pq://127.0.0.1:9653/v1/iam/.well-known/jwks",
	} {
		_, err := c.FetchKey(context.Background(), ep, "k1")
		if !errors.Is(err, transport.ErrPurePQRequired) {
			t.Fatalf("FetchKey(%q): err=%v, want ErrPurePQRequired", ep, err)
		}
	}
}
