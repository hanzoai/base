package org

import (
	"errors"
	"net/http"
	"testing"

	"zap-proto.io/go/transport"
)

func TestOrgInternalClientsFailClosedOnNonPurePQZAP(t *testing.T) {
	t.Setenv("HANZO_PQ_TLS_DIR", "")
	t.Setenv("HANZO_ZAP_TLS_CERT", "")
	t.Setenv("HANZO_ZAP_TLS_KEY", "")
	t.Setenv("HANZO_ZAP_TLS_CA", "")
	t.Setenv("COMPLIANCE_ZAP_TLS_CERT", "")
	t.Setenv("COMPLIANCE_ZAP_TLS_KEY", "")
	t.Setenv("COMPLIANCE_ZAP_TLS_CA", "")

	// KMS must refuse non-Pure-PQ zap+tls:// fail closed.
	if _, err := NewKMSClient("zap+tls://kms.hanzo.svc:9999", "", ""); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("NewKMSClient(zap+tls://): err=%v, want ErrPurePQRequired", err)
	}

	// IAM resolveIAM must refuse zap+tls:// fail closed.
	u, hc := resolveIAM("zap+tls://iam.hanzo.svc:9653", 0)
	req, _ := http.NewRequest(http.MethodGet, u+"/v1/iam/oauth/userinfo", nil)
	if _, err := hc.Do(req); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("resolveIAM(zap+tls://): err=%v, want ErrPurePQRequired", err)
	}

	// ComplianceClient must refuse zap://, zap+tls://, and certless zap+pq:// fail closed.
	for _, ep := range []string{
		"zap://compliance.hanzo.svc:9655",
		"zap+tls://compliance.hanzo.svc:9655",
		"zap+pq://compliance.hanzo.svc:9655",
	} {
		cc := NewComplianceClient(ep, "k")
		if _, err := cc.GetKYCStatus("app-1"); !errors.Is(err, transport.ErrPurePQRequired) {
			t.Fatalf("ComplianceClient(%q): err=%v, want ErrPurePQRequired", ep, err)
		}
	}
}
