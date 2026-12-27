package picker_test

import (
	"fmt"
	"testing"

	"hanzo.ai/base/tools/picker"
	"hanzo.ai/base/tools/search"
)

func makeBenchSearchResult(n int) *search.Result {
	items := make([]map[string]any, n)
	for i := range n {
		items[i] = map[string]any{
			"id":             fmt.Sprintf("rec_%06d", i),
			"collectionId":   "col_posts_001",
			"collectionName": "posts",
			"title":          "Benchmarking Hanzo Base Data Layer Performance",
			"slug":           fmt.Sprintf("bench-post-%d", i),
			"status":         "published",
			"views":          1000 + i,
			"active":         true,
			"description":    "<p>Detailed description of the record for excerpt modifier benchmarking.</p>",
			"createdAt":      "2026-12-27 00:00:00.000Z",
			"updatedAt":      "2026-12-27 00:00:00.000Z",
			"expand": map[string]any{
				"author": map[string]any{
					"id":     "usr_001",
					"name":   "Alice",
					"email":  "alice@hanzo.ai",
					"avatar": "a.png",
				},
			},
		}
	}
	return &search.Result{
		Page:       1,
		PerPage:    n,
		TotalItems: n,
		TotalPages: 1,
		Items:      items,
	}
}

func BenchmarkPick_RecordList(b *testing.B) {
	data := makeBenchSearchResult(30)
	fields := "id,title,status,expand.author.name,description:excerpt(30,true)"

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := picker.Pick(data, fields); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPick_WildcardWithException(b *testing.B) {
	data := makeBenchSearchResult(30)
	fields := "*,expand.author.id,expand.author.name"

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := picker.Pick(data, fields); err != nil {
			b.Fatal(err)
		}
	}
}
