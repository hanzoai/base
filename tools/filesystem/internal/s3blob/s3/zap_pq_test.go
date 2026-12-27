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

	c := &S3{
		Bucket:       "bkt",
		Region:       "us-east-1",
		Endpoint:     "zap+pq://s3.hanzo.svc:18901",
		AccessKey:    "ak",
		SecretKey:    "sk",
		UsePathStyle: true,
	}
	if got := c.URL("dir/file.txt"); got != "http://s3.hanzo.svc:18901/bkt/dir/file.txt" {
		t.Fatalf("URL() = %q, want http://s3.hanzo.svc:18901/bkt/dir/file.txt", got)
	}
	if _, err := c.GetObject(context.Background(), "dir/file.txt"); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("zap+pq:// without certs: err=%v, want ErrPurePQRequired", err)
	}

	for _, bad := range []string{"zap://s3.hanzo.svc:18901", "zap+tls://s3.hanzo.svc:18901"} {
		badClient := &S3{
			Bucket:       "bkt",
			Region:       "us-east-1",
			Endpoint:     bad,
			AccessKey:    "ak",
			SecretKey:    "sk",
			UsePathStyle: true,
		}
		if _, err := badClient.GetObject(context.Background(), "k"); !errors.Is(err, transport.ErrPurePQRequired) {
			t.Fatalf("GetObject(%q): err=%v, want ErrPurePQRequired", bad, err)
		}
	}
}
