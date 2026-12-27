package inflector_test

import (
	"testing"

	"hanzo.ai/base/tools/inflector"
)

func BenchmarkColumnify_Clean(b *testing.B) {
	inputs := []string{"posts", "users.email", "demo_collection", "__auth_users", "created"}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		for _, in := range inputs {
			_ = inflector.Columnify(in)
		}
	}
}

func BenchmarkColumnify_Dirty(b *testing.B) {
	inputs := []string{"@test!abc", "#test?abc", "123test(123)#", " test col "}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		for _, in := range inputs {
			_ = inflector.Columnify(in)
		}
	}
}

func BenchmarkSnakecase_Headers(b *testing.B) {
	headers := []string{
		"Accept",
		"Accept-Encoding",
		"Authorization",
		"Content-Type",
		"User-Agent",
		"X-Forwarded-For",
		"X-Request-ID",
		"X-Org-Id",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		for _, h := range headers {
			_ = inflector.Snakecase(h)
		}
	}
}
