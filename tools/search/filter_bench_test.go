package search_test

import (
	"testing"

	"hanzo.ai/base/tools/search"
	"hanzo.ai/orm/dialect"
	"hanzo.ai/orm/query"
)

func BenchmarkFilterBuildExpr_Simple(b *testing.B) {
	resolver := search.NewSimpleFieldResolver(dialect.SQLite{}, `^\w+[\w\.]*$`)
	filter := search.FilterData(`status = 'active' && views >= 100 && title ~ 'hanzo'`)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		expr, err := filter.BuildExpr(resolver)
		if err != nil {
			b.Fatal(err)
		}
		_ = expr.Build(nil, query.Params{})
	}
}

func BenchmarkFilterBuildExpr_WithPlaceholders(b *testing.B) {
	resolver := search.NewSimpleFieldResolver(dialect.SQLite{}, `^\w+[\w\.]*$`)
	filter := search.FilterData(`title = {:title} && status = {:status} && count >= {:min}`)
	params := query.Params{"title": "hello world", "status": "published", "min": 42}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		expr, err := filter.BuildExpr(resolver, params)
		if err != nil {
			b.Fatal(err)
		}
		_ = expr.Build(nil, query.Params{})
	}
}

func BenchmarkFilterBuildExpr_Complex(b *testing.B) {
	resolver := search.NewSimpleFieldResolver(dialect.SQLite{}, `^\w+[\w\.]*$`)
	filter := search.FilterData(`(status = 'active' || status = 'pending') && (meta.score > 10 && author != '' && title !~ 'spam')`)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		expr, err := filter.BuildExpr(resolver)
		if err != nil {
			b.Fatal(err)
		}
		_ = expr.Build(nil, query.Params{})
	}
}
