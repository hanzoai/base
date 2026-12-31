package tasks

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"zap-proto.io/go/transport"
)

func TestTasksFailClosedOnPurePQZAP(t *testing.T) {
	t.Setenv("HANZO_PQ_TLS_DIR", "")
	t.Setenv("HANZO_ZAP_TLS_CERT", "")
	t.Setenv("HANZO_ZAP_TLS_KEY", "")
	t.Setenv("HANZO_ZAP_TLS_CA", "")
	t.Setenv("TASKS_ZAP_TLS_CERT", "")
	t.Setenv("TASKS_ZAP_TLS_KEY", "")
	t.Setenv("TASKS_ZAP_TLS_CA", "")

	var httpHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	// zap+pq:// with missing certs must fail closed and NEVER fall back to HTTP or local execution.
	var localRan atomic.Bool
	c := New(srv.URL, "zap+pq://127.0.0.1:19999", func(string, map[string]any) {
		localRan.Store(true)
	})
	t.Cleanup(c.Stop)

	if err := c.Now("billing.sync", map[string]any{"k": "v"}); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("Now(zap+pq://) without certs: err=%v, want ErrPurePQRequired", err)
	}
	if err := c.Add("periodic", "30s", func() { localRan.Store(true) }); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("Add(zap+pq://) without certs: err=%v, want ErrPurePQRequired", err)
	}
	if httpHits.Load() != 0 {
		t.Fatalf("zap+pq:// silently downgraded to HTTP (%d hits)", httpHits.Load())
	}
	if localRan.Load() {
		t.Fatal("zap+pq:// silently fell back to local execution")
	}

	// Non-pure-PQ zap+tls:// must fail closed.
	c2 := New("", "zap+tls://127.0.0.1:19999", nil)
	t.Cleanup(c2.Stop)
	if err := c2.Now("x", nil); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("Now(zap+tls://): err=%v, want ErrPurePQRequired", err)
	}

	// Canonical zap:// on zapAddr must enforce Pure-PQ fail-closed without certs
	// and never fall back to HTTP or local execution.
	cZap := New(srv.URL, "zap://127.0.0.1:19999", func(string, map[string]any) {
		localRan.Store(true)
	})
	t.Cleanup(cZap.Stop)
	if err := cZap.Now("billing.sync", map[string]any{"k": "v"}); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("Now(zap://) without certs: err=%v, want ErrPurePQRequired", err)
	}
	if httpHits.Load() != 0 {
		t.Fatalf("zap:// silently downgraded to HTTP (%d hits)", httpHits.Load())
	}
	if localRan.Load() {
		t.Fatal("zap:// silently fell back to local execution")
	}

	// Canonical zap:// on tasksURL must fail closed without Pure-PQ certs.
	c3 := New("zap://127.0.0.1:19999", "", nil)
	t.Cleanup(c3.Stop)
	if err := c3.post("/v1/tasks/namespaces/default/workflows", map[string]any{}); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("tasksURL(zap://): err=%v, want ErrPurePQRequired", err)
	}
}
