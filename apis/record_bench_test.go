package apis_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"hanzo.ai/base/apis"
	"hanzo.ai/base/tests"
)

func setupBenchRouter(b *testing.B) (http.Handler, func()) {
	b.Helper()

	app, err := tests.NewTestApp()
	if err != nil {
		b.Fatal(err)
	}

	r, err := apis.NewRouter(app)
	if err != nil {
		app.Cleanup()
		b.Fatal(err)
	}

	mux, err := r.BuildMux()
	if err != nil {
		app.Cleanup()
		b.Fatal(err)
	}

	return mux, app.Cleanup
}

func BenchmarkAPI_RecordsList_EndToEnd(b *testing.B) {
	mux, cleanup := setupBenchRouter(b)
	defer cleanup()

	b.Run("Default", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			req := httptest.NewRequest(http.MethodGet, "/v1/collections/demo2/records?filter=active=true&sort=-created", nil)
			req.Header.Set("Accept", "application/json")
			req.Header.Set("User-Agent", "hanzo-bench/1.0")
			req.Header.Set("X-Request-Id", "req-001")
			req.Header.Set("X-Forwarded-For", "10.0.0.1")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				b.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
		}
	})

	b.Run("WithFieldsPicker", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			req := httptest.NewRequest(http.MethodGet, "/v1/collections/demo2/records?filter=active=true&fields=id,title,active", nil)
			req.Header.Set("Accept", "application/json")
			req.Header.Set("User-Agent", "hanzo-bench/1.0")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				b.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
		}
	})

	b.Run("RecordView", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			req := httptest.NewRequest(http.MethodGet, "/v1/collections/demo2/records/0yxhwia2amd8gec", nil)
			req.Header.Set("Accept", "application/json")
			req.Header.Set("User-Agent", "hanzo-bench/1.0")
			req.Header.Set("X-Request-Id", "req-002")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				b.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
		}
	})
}
