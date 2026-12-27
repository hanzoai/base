package core_test

import (
	"encoding/json"
	"testing"

	"hanzo.ai/base/core"
	"hanzo.ai/base/tests"
	"hanzo.ai/base/tools/search"
)

func makeBenchCollection() *core.Collection {
	c := core.NewBaseCollection("bench_posts")
	c.Fields.Add(
		&core.TextField{Name: "title"},
		&core.TextField{Name: "slug"},
		&core.TextField{Name: "summary"},
		&core.TextField{Name: "body"},
		&core.NumberField{Name: "views"},
		&core.NumberField{Name: "likes"},
		&core.BoolField{Name: "active"},
		&core.BoolField{Name: "featured"},
		&core.SelectField{Name: "status", Values: []string{"draft", "published", "archived"}},
		&core.RelationField{Name: "author", CollectionId: "_users_auth_"},
		&core.FileField{Name: "cover"},
		&core.AutodateField{Name: "created", OnCreate: true},
		&core.AutodateField{Name: "updated", OnCreate: true, OnUpdate: true},
	)
	return c
}

func BenchmarkRecord_PublicExport_MarshalJSON(b *testing.B) {
	col := makeBenchCollection()
	rec := core.NewRecord(col)
	rec.Id = "rec_00000000001"
	rec.Set("title", "Hanzo Base Performance")
	rec.Set("slug", "hanzo-base-perf")
	rec.Set("summary", "Optimizing record serialization")
	rec.Set("body", "Full article body text here.")
	rec.Set("views", 1234)
	rec.Set("likes", 99)
	rec.Set("active", true)
	rec.Set("featured", false)
	rec.Set("status", "published")
	rec.Set("author", "usr_001")
	_ = rec.PostScan()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		raw, err := json.Marshal(rec)
		if err != nil || len(raw) == 0 {
			b.Fatal(err)
		}
	}
}

func BenchmarkRecord_LoadAndSet(b *testing.B) {
	col := makeBenchCollection()
	payload := map[string]any{
		"title":    "Hanzo Base Performance",
		"slug":     "hanzo-base-perf",
		"summary":  "Optimizing record loading",
		"body":     "Full article body text here.",
		"views":    1234,
		"likes":    99,
		"active":   true,
		"featured": false,
		"status":   "published",
		"author":   "usr_001",
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		rec := core.NewRecord(col)
		rec.Load(payload)
	}
}

func BenchmarkRecord_CloneAndFresh(b *testing.B) {
	col := makeBenchCollection()
	rec := core.NewRecord(col)
	rec.Id = "rec_00000000001"
	rec.Set("title", "Hanzo Base Performance")
	rec.Set("views", 1234)
	rec.Set("active", true)
	_ = rec.PostScan()

	b.Run("Clone", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			_ = rec.Clone()
		}
	})

	b.Run("Fresh", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			_ = rec.Fresh()
		}
	})
}

func BenchmarkRecordFieldResolver_BuildExpr(b *testing.B) {
	app, err := tests.NewTestApp()
	if err != nil {
		b.Fatal(err)
	}
	defer app.Cleanup()

	col, err := app.FindCollectionByNameOrId("demo2")
	if err != nil {
		b.Fatal(err)
	}
	user, err := app.FindAuthRecordByEmail("users", "test@example.com")
	if err != nil {
		b.Fatal(err)
	}

	reqInfo := &core.RequestInfo{
		Context: core.RequestInfoContextDefault,
		Method:  "GET",
		Query:   map[string]string{"page": "1"},
		Headers: map[string]string{"x_org_id": "hanzo"},
		Auth:    user,
	}

	b.Run("PlainFilter", func(b *testing.B) {
		filter := search.FilterData(`active = true && title ~ 'test'`)
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			resolver := core.NewRecordFieldResolver(app, col, reqInfo, false)
			if _, err := filter.BuildExpr(resolver); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("AuthRuleFilter", func(b *testing.B) {
		filter := search.FilterData(`@request.auth.id != '' && active = true`)
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			resolver := core.NewRecordFieldResolver(app, col, reqInfo, true)
			if _, err := filter.BuildExpr(resolver); err != nil {
				b.Fatal(err)
			}
		}
	})
}
