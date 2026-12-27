package router_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"hanzo.ai/base/tools/router"
)

func BenchmarkRouter_ServeJSON_NoFields(b *testing.B) {
	r := router.NewRouter(func(w http.ResponseWriter, req *http.Request) (*router.Event, router.EventCleanupFunc) {
		return &router.Event{Response: w, Request: req}, nil
	})
	for range 5 {
		r.BindFunc(func(e *router.Event) error {
			return e.Next()
		})
	}
	payload := map[string]any{
		"id":     "rec_12345",
		"title":  "Hello Hanzo Base",
		"status": "active",
		"count":  42,
	}
	r.GET("/v1/items/{id}", func(e *router.Event) error {
		return e.JSON(http.StatusOK, payload)
	})
	mux, err := r.BuildMux()
	if err != nil {
		b.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/items/rec_12345?page=1&perPage=30", nil)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status=%d", rec.Code)
		}
	}
}

func BenchmarkRouter_ServeJSON_WithFields(b *testing.B) {
	r := router.NewRouter(func(w http.ResponseWriter, req *http.Request) (*router.Event, router.EventCleanupFunc) {
		return &router.Event{Response: w, Request: req}, nil
	})
	for range 5 {
		r.BindFunc(func(e *router.Event) error {
			return e.Next()
		})
	}
	payload := map[string]any{
		"id":     "rec_12345",
		"title":  "Hello Hanzo Base",
		"status": "active",
		"count":  42,
	}
	r.GET("/v1/items/{id}", func(e *router.Event) error {
		return e.JSON(http.StatusOK, payload)
	})
	mux, err := r.BuildMux()
	if err != nil {
		b.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/items/rec_12345?fields=id,title", nil)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status=%d", rec.Code)
		}
	}
}
