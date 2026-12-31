package cloudsql

import (
	"errors"
	"testing"

	"hanzo.ai/base/tests"
	"hanzo.ai/base/tools/zappq"
	"zap-proto.io/go/transport"
)

func TestCloudSQLMetaURLFailClosedOnNonPurePQZAP(t *testing.T) {
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	defer app.Cleanup()

	if err := Register(app, Config{
		Enabled: true,
		MetaURL: "zap+tls://base-meta.hanzo.svc:8080",
	}); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("Register(MetaURL=zap+tls://): err=%v, want ErrPurePQRequired", err)
	}

	if err := Register(app, Config{
		Enabled: true,
		MetaURL: "zap-http://base-meta.hanzo.svc:8080",
	}); !errors.Is(err, zappq.ErrZapHTTPForbidden) {
		t.Fatalf("Register(MetaURL=zap-http://): err=%v, want ErrZapHTTPForbidden", err)
	}
}

func TestCloudSQLMetaURLAcceptsCanonicalZapAndCutoverAliasesFailClosedWithoutCerts(t *testing.T) {
	t.Setenv("HANZO_PQ_TLS_DIR", "")
	t.Setenv("HANZO_ZAP_TLS_CERT", "")
	t.Setenv("HANZO_ZAP_TLS_KEY", "")
	t.Setenv("HANZO_ZAP_TLS_CA", "")
	t.Setenv("CLOUDSQL_ZAP_TLS_CERT", "")
	t.Setenv("CLOUDSQL_ZAP_TLS_KEY", "")
	t.Setenv("CLOUDSQL_ZAP_TLS_CA", "")

	for _, ep := range []string{"zap://127.0.0.1:19998", "zap+pq://127.0.0.1:19998"} {
		app, err := tests.NewTestApp()
		if err != nil {
			t.Fatal(err)
		}
		if err := Register(app, Config{
			Enabled: true,
			MetaURL: ep,
		}); err != nil {
			app.Cleanup()
			t.Fatalf("Register(%s): %v", ep, err)
		}
		app.Cleanup()
	}
}
