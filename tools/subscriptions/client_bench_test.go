package subscriptions_test

import (
	"testing"

	"hanzo.ai/base/tools/subscriptions"
)

func BenchmarkClientSubscriptions_Miss(b *testing.B) {
	c := subscriptions.NewDefaultClient()
	c.Subscribe(
		"posts/*",
		"comments/abc123",
		`notifications/*?options={"query":{"filter":"read=false"}}`,
		"users/u001",
		"tasks/*",
	)
	prefixes := []string{
		"orders/ord999?",
		"col_orders_123/ord999?",
		"orders/*?",
		"col_orders_123/*?",
		"orders?",
		"col_orders_123?",
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		for _, p := range prefixes {
			_ = c.Subscriptions(p)
		}
	}
}

func BenchmarkClientSubscriptions_Hit(b *testing.B) {
	c := subscriptions.NewDefaultClient()
	c.Subscribe(
		"posts/*",
		"comments/abc123",
		`notifications/*?options={"query":{"filter":"read=false"}}`,
		"users/u001",
		"tasks/*",
	)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		subs := c.Subscriptions("posts/*?")
		if len(subs) != 1 {
			b.Fatalf("expected 1, got %d", len(subs))
		}
	}
}

func BenchmarkClientSubscribe(b *testing.B) {
	subs := []string{
		"posts/*",
		"comments/abc123",
		`notifications/*?options={"query":{"filter":"read=false"},"headers":{"X-Org-Id":"hanzo"}}`,
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		c := subscriptions.NewDefaultClient()
		c.Subscribe(subs...)
	}
}
