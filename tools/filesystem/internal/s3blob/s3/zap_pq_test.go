package s3

import (
	"context"
	"errors"
	"testing"

	"zap-proto.io/go/transport"
)

func TestS3ZAPEndpointURLAndFailClosed(t *testing.T) {
	t.Setenv("HANZO_PQ_TLS_DIR", "")
	t.Setenv("HANZO_ZAP_TLS_CERT", "")
	t.Setenv("HANZO_ZAP_TLS_KEY", "")
	t.Setenv("HANZO_ZAP_TLS_CA", "")
	t.Setenv("S3_ZAP_TLS_CERT", "")
	t.Setenv("S3_ZAP_TLS_KEY", "")
	t.Setenv("S3_ZAP_TLS_CA", "")

	for _, ep := range []string{"zap://s3.hanzo.svc:18901", "zap+pq://s3.hanzo.svc:18901"} {
		c := &S3{
			Bucket:       "bkt",
			Region:       "us-east-1",
			Endpoint:     ep,
			AccessKey:    "ak",
			SecretKey:    "sk",
			UsePathStyle: true,
		}
		if got := c.URL("dir/file.txt"); got != "http://s3.hanzo.svc:18901/bkt/dir/file.txt" {
			t.Fatalf("URL(%q) = %q, want http://s3.hanzo.svc:18901/bkt/dir/file.txt", ep, got)
		}
		if _, err := c.GetObject(context.Background(), "dir/file.txt"); !errors.Is(err, transport.ErrPurePQRequired) {
			t.Fatalf("%s without certs: err=%v, want ErrPurePQRequired", ep, err)
		}
	}

	badClient := &S3{
		Bucket:       "bkt",
		Region:       "us-east-1",
		Endpoint:     "zap+tls://s3.hanzo.svc:18901",
		AccessKey:    "ak",
		SecretKey:    "sk",
		UsePathStyle: true,
	}
	if _, err := badClient.GetObject(context.Background(), "k"); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("GetObject(zap+tls://): err=%v, want ErrPurePQRequired", err)
	}
}
