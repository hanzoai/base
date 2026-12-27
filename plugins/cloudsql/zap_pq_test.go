package cloudsql

import (
	"errors"
	"testing"

	"hanzo.ai/base/tests"
	"zap-proto.io/go/transport"
)

func TestCloudSQLMetaURLFailClosedOnNonPurePQZAP(t *testing.T) {
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	defer app.Cleanup()

	for _, bad := range []string{"zap://base-meta.hanzo.svc:8080", "zap+tls://base-meta.hanzo.svc:8080"} {
		err := Register(app, Config{
			Enabled: true,
			MetaURL: bad,
		})
		if !errors.Is(err, transport.ErrPurePQRequired) {
			t.Fatalf("Register(MetaURL=%q): err=%v, want ErrPurePQRequired", bad, err)
		}
	}
}

func TestCloudSQLMetaURLAcceptsZapPQAndFailsClosedWithoutCerts(t *testing.T) {
	t.Setenv("HANZO_PQ_TLS_DIR", "")
	t.Setenv("HANZO_ZAP_TLS_CERT", "")
	t.Setenv("HANZO_ZAP_TLS_KEY", "")
	t.Setenv("HANZO_ZAP_TLS_CA", "")
	t.Setenv("CLOUDSQL_ZAP_TLS_CERT", "")
	t.Setenv("CLOUDSQL_ZAP_TLS_KEY", "")
	t.Setenv("CLOUDSQL_ZAP_TLS_CA", "")

	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	defer app.Cleanup()

	if err := Register(app, Config{
		Enabled: true,
		MetaURL: "zap+pq://127.0.0.1:19998",
	}); err != nil {
		t.Fatalf("Register(zap+pq://): %v", err)
	}
}
